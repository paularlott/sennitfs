#!/bin/sh
# A cache on a disk that two mounts share, with a real cluster in a container of
# its own: files are read with all chunk servers stopped, chunks are damaged, it
# is pruned while both use it, and its disk is full.
#   test/cache.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-cache-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/cache.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 400 docker run --rm --privileged --memory 6g --cpus 4 --name $name -v "$tmp:/t:ro" -v /data --tmpfs /small:size=40m alpine:latest sh /t/cache.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q python3 coreutils procps
cd /data
/t/sennit dev --dir /data/dev --chunks 3 --disks 2 --s3 0 --nfs 0 >dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
kill $dev; wait $dev || true # it only made the configurations
# The keys went with the data of the masters. The cluster key works for all.
sed -i 's|^key_file = .*|cluster_key_file = "/data/dev/cluster.key"|' dev/c?.toml
rm -rf dev/m?/ dev/c?/
for i in m1 m2 m3; do sed -i -E '/^ *(down_wait|scan_every|delete_wait|unused_time|balance_mbps) /d; s/^\[master\]/[master]\ndown_wait = "20s"\nscan_every = "3s"\ndelete_wait = "5s"\nunused_time = "5s"\nbalance_mbps = 60\nno_balance = true/' dev/$i.toml; done
run() { /t/sennit run --config /data/dev/$1.toml >>/data/dev/$1.log 2>&1 & }
# The mount has m1's configuration too: only what "run" started is stopped.
stop() { pkill ${2:--TERM} -f "run --config /data/dev/$1.toml" || true; while pgrep -f "run --config /data/dev/$1.toml" >/dev/null; do sleep 0.1; done; }
for i in m1 m2 m3 c1 c2 c3; do run $i; done
s() { /t/sennit "$@" --config /data/dev/m1.toml; }
for i in $(seq 60); do s status 2>/dev/null | grep -q " active " && [ "$(s status | grep -c " up ")" = 3 ] && break; sleep 0.5; done


mount_() { mkdir -p /$1; n=$1; shift; /t/sennit mount --config /data/dev/m1.toml --content-cache-mb 16 "$@" /$n 2>>/data/$n.log & for i in $(seq 100); do grep -q " /$n fuse" /proc/mounts && break; sleep 0.1; done; }
umount_() { umount /$1; while pgrep -f "content-cache-mb 16 .*/$1\$" >/dev/null; do sleep 0.1; done; }
sums() { (cd $1/bkt && find . -type f | sort | xargs md5sum | md5sum | cut -c1-32); }
drop() { echo 3 >/proc/sys/vm/drop_caches 2>/dev/null || true; }
size() { du -sm ${1:-/data/cache} | cut -f1; }
s bucket create bkt

mount_ a --disk-cache /data/cache=1GB; mount_ b --disk-cache /data/cache=1GB
python3 - <<'P'
import os
for i in range(2000): open(f"/a/bkt/s{i}", "wb").write(os.urandom(5000))
for i in range(5): open(f"/a/bkt/l{i}", "wb").write(os.urandom(20_000_000))
P
want=$(sums /a); sleep 2
is "both mounts see the same" "$(sums /b)" "$want"
echo "note $(size) MB in $(find /data/cache -type f | wc -l) files"
umount_ a; umount_ b

mount_ b --disk-cache /data/cache=1GB
ls -lR /b >/dev/null
for i in c1 c2 c3; do stop $i; done
is "read with no chunk server, after a restart" "$(timeout 60 sh -c "cd /b/bkt && find . -type f | sort | xargs md5sum | md5sum | cut -c1-32")" "$want"
for i in c1 c2 c3; do run $i; done
for i in $(seq 60); do [ "$(s status | grep -c " up ")" = 3 ] && break; sleep 0.5; done
umount_ b

# Damaged ones are noticed, and fetched again.
find /data/cache -type f | head -300 | while read f; do printf damaged! | dd of=$f bs=1 seek=100 conv=notrunc 2>/dev/null; done
mount_ a --disk-cache /data/cache=1GB
is "right with damaged chunks in the cache" "$(sums /a)" "$want"
is "and it was noticed" "$(grep -c "is damaged" a.log)" 300

# A gateway or mount has the least there is, 1 GB: more than that goes through.
mount_ b --disk-cache /data/cache=1GB
(for i in $(seq 40); do head -c 20000000 /dev/urandom >/a/bkt/p$i; done) & w=$!
(for i in $(seq 40); do head -c 20000000 /dev/urandom >/b/bkt/q$i; done); wait $w
sleep 2; n=$(size); echo "note $n MB after 1600 MB more"
is "pruned" "$([ $n -le 1000 ] && [ $n -ge 600 ] && echo yes)" yes
umount_ b

# A full disk costs the cache, not the files.
mount_ b --disk-cache /small/cache=1GB
is "right with a full disk" "$(cd /b/bkt && cat s* l* | md5sum)" "$(cd /a/bkt && cat s* l* | md5sum)"
is "and it says so" "$(grep -c "can't be written" b.log)" 1
umount_ b

# How fast: from the chunk servers on this machine, and from the disk.
mount_ b; drop; t=$(date +%s%N); cat /b/bkt/q1? >/dev/null; echo "note 200 MB without in $((($(date +%s%N)-t)/1000000)) ms"; umount_ b
mount_ b --disk-cache /data/cache=1GB; cat /b/bkt/q1? >/dev/null; sleep 1; umount_ b
mount_ b --disk-cache /data/cache=1GB; drop; t=$(date +%s%N); cat /b/bkt/q1? >/dev/null; echo "note 200 MB from it in $((($(date +%s%N)-t)/1000000)) ms"
/t/sennit mount --config /data/dev/m1.toml --disk-cache /b/cache=1GB /b 2>&1 | grep -q "can't be inside the mount" && echo "ok a cache in the mount is refused"
grep -hE "level=ERROR|panic" dev/*.log a.log b.log | head -5
exit $fails
