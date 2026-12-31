#!/bin/sh
# Times copying a real tree of small files onto SennitFS, over NFS or through a
# FUSE mount, and then rsync from there to another folder on it. Everything runs
# in one container.
#   test/tree.sh FOLDER [3|4|fuse] [SECONDS_PER_STEP]
# The folder is only read; .git is left out. SENNIT is a binary to use instead
# of building one, FILES copies only so many files, RSYNCS repeats the second step,
# PARALLEL=8 also runs so many rsyncs at once, each on some of the folders, FLOOR=1
# the same rsync in memory, without SennitFS,
# MADE uses so many made up files of 1 to 4 KiB, 100 in a folder, instead of FOLDER,
# DEV has more flags for "sennit dev", KEEP=1 profiles.
set -eu
if [ "${1:-}" != inside ]; then
	src=$(cd "$1" && pwd); cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-tree-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	if [ -n "${SENNIT:-}" ]; then cp "$SENNIT" "$tmp/sennit"; else
		CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/tree.sh "$tmp/"
	docker run --rm --privileged --cpus 10 --memory 12g --name $name -v "$tmp:/t:ro" -v "$src:/src:ro" -v /data alpine:latest \
		sh /t/tree.sh inside "${2:-3}" "${3:-100}" "${DEV:-}" "${FILES:-0}" "${RSYNCS:-1}" "${MADE:-0}" "${CHECK:-1}" "${PARALLEL:-0}" "${FLOOR:-}"
	exit
fi
v=$2; limit=$3; dev=$4; files=$5; rsyncs=$6; made=$7; CHECK=$8; parallel=$9; shift; floor=$9
apk add -q nfs-utils rsync tar coreutils procps python3 diffutils
/t/sennit dev --dir /data/dev $dev >/data/out 2>&1 & pid=$!
for i in $(seq 100); do grep -q "is running" /data/out && break; sleep 0.3; done
grep -q "is running" /data/out || { cat /data/out; exit 1; }
if [ $v = fuse ]; then
	# With a key for this bucket alone, for which the most is checked. A binary from
	# before there were such keys is timed with the cluster key.
	conf=/data/dev/m1.toml
	if /t/sennit key create bench --role mount --bucket demo --out /data/bench.key --config $conf 2>/dev/null; then
		conf=/data/bench.toml; sed 's|^key_file = .*|key_file = "/data/bench.key"|' /data/dev/mount.toml >$conf
	fi
	mkdir -p /mnt/s; SENNIT_TIMES=/data/times /t/sennit mount --config $conf --path demo /mnt/s 2>/data/mount.log & mnt=$!
	for i in $(seq 50); do grep -q " /mnt/s fuse" /proc/mounts && break; sleep 0.1; done
	grep -q " /mnt/s fuse" /proc/mounts || { cat /data/mount.log; exit 1; }
elif [ $v = 3 ]; then o=vers=3,nolock,mountport=7795,mountproto=tcp; else o=vers=4.0; fi
[ $v = fuse ] || { mkdir -p /mnt/s; mount -t nfs -o $o,proto=tcp,port=7795,hard,noatime,rsize=1048576,wsize=1048576 127.0.0.1:/demo /mnt/s; }
# The tree in memory, so that reading it isn't what is timed.
mkdir /mem; mount -t tmpfs -o size=6g none /mem; 
if [ $made != 0 ]; then python3 -c '
import os, sys
for n in range(int(sys.argv[1])):
    d = f"/mem/{n // 10000}/{n // 100 % 100}"
    if n % 100 == 0:
        os.makedirs(d)
    with open(f"{d}/{n}.php", "wb") as f:
        f.write(os.urandom(1024 + n * 7919 % 3072))
' $made
elif [ $files = 0 ]; then tar -C /src --exclude=./.git -cf - . 2>/dev/null | tar -C /mem -xf -; else
	(cd /src; find . -path ./.git -prune -o -type f -print | head -n $files | tar -cf - -T - 2>/dev/null) | tar -C /mem -xf -
fi

total=$(find /mem -type f | wc -l); echo "$total files"
ops() { awk '/device .* mounted on \/mnt\/s / {on=1} /per-op/ {if (on) p=1; next} p && /:/ {sub(":","",$1); print $1, $2, $8}' /proc/self/mountstats; }
step() { # name, folder it fills, command
	[ $v != fuse ] || { kill -USR1 $mnt; sleep 0.3; }
	ops >/tmp/before; s=$(date +%s.%N)
	code=0; timeout -s KILL $limit sh -c "$3" || code=$?
	t=$(echo "$(date +%s.%N) - $s" | bc); ops >/tmp/after
	n=$([ $code = 0 ] && echo $total || find $2 -type f | wc -l)
	echo "$1: $n files in $t s, $(echo "$n / $t" | bc) files/s$([ $code = 0 ] || echo " (stopped, code $code)")"
	[ $v != fuse ] || { rm -f /data/times; kill -USR1 $mnt; sleep 0.3; sed 's/^/  /' /data/times; }
	awk 'NR==FNR {b[$1]=$2; m[$1]=$3; next} $2-b[$1] > '$n'/50 {c=$2-b[$1]; t=$3-m[$1]; printf "  %-12s %5.2f a file, %6.3f ms each, %6.3f ms a file\n", $1, c/'$n', t/c, t/'$n'}' /tmp/before /tmp/after
}
step "copied in, 8 at once" /mnt/s/a "mkdir /mnt/s/a; cd /mem; ls -A | xargs -P 8 -I{} cp -a --no-preserve=links {} /mnt/s/a/"
for i in $(seq $rsyncs); do
	sync; sleep 2; echo 3 >/proc/sys/vm/drop_caches # so that it reads from the disk
	to=b; [ $i = 1 ] || to=b$i
	step "rsync -a a/ $to/" /mnt/s/$to "rsync -a /mnt/s/a/ /mnt/s/$to/"
done
if [ -n "$CHECK" ]; then # content, names, and with rsync owner, mode and time
	diff -r --no-dereference /mem /mnt/s/b >/data/diff 2>&1 || true
	(rsync -ani --delete /mem/ /mnt/s/a/ | grep -v " \./$"; rsync -ani --delete /mnt/s/a/ /mnt/s/b/) >>/data/diff 2>&1 || true
	if [ -s /data/diff ]; then echo "the copy isn't right, $(wc -l </data/diff) differences:"; head -5 /data/diff | cut -c1-200; else echo "the copy is right"; fi
fi
grep -h TRACE /data/dev/*.log 2>/dev/null | awk '{k=$2; for (i=3; i<NF-1; i++) k=k" "$i; v=$NF; sub("us","",v); n[k]+=$(NF-1); t[k]+=v*$(NF-1)} END {for (k in n) printf "  %-26s %8d %7.0f us\n", k, n[k], t[k]/n[k]}' | sort # by a binary made to
[ $parallel = 0 ] || step "$parallel rsyncs at once" /mnt/s/p "mkdir /mnt/s/p; cd /mnt/s/a; find . -mindepth 1 -maxdepth 1 | xargs -P $parallel -I{} rsync -a {} /mnt/s/p/"
[ $v != fuse ] || grep -E "VmHWM" /proc/$mnt/status
[ -z "$floor" ] || { s=$(date +%s.%N); mkdir /mem2; mount -t tmpfs -o size=6g none /mem2; rsync -a /mem/ /mem2/; echo "the same in memory, without SennitFS: $(echo "$(date +%s.%N) - $s" | bc) s"; }
[ $v != fuse ] || { grep -v INFO /data/mount.log | tail -5; kill -INT $mnt; wait $mnt || echo "the mount ended badly"; }
kill -INT $pid; wait $pid || true
umount -l /mnt/s 2>/dev/null || true
