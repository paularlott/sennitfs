#!/bin/sh
# Copies on disks with tags, with a real cluster in a container of its own:
# rules change, chunks nobody reads move away and come back, copies share a
# server where there is only one, while files are written and the active master
# and a chunk server are killed. All content is read back at the end.
#   test/place.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-place-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/place.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 400 docker run --rm --privileged --memory 6g --cpus 4 --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/place.sh inside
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
for i in m1 m2 m3; do sed -i -E '/^ *(down_wait|scan_every|delete_wait|unused_time|balance_mbps|ticket_time|leftover_wait) /d; s/^\[master\]/[master]\ndown_wait = "20s"\nscan_every = "3s"\ndelete_wait = "5s"\nunused_time = "5s"\nticket_time = "20s"\nleftover_wait = "40s"\nbalance_mbps = 60\nno_balance = true/' dev/$i.toml; done
run() { /t/sennit run --config /data/dev/$1.toml >>/data/dev/$1.log 2>&1 & }
# The mount has m1's configuration too: only what "run" started is stopped.
stop() { pkill ${2:--TERM} -f "run --config /data/dev/$1.toml" || true; while pgrep -f "run --config /data/dev/$1.toml" >/dev/null; do sleep 0.1; done; }
for i in m1 m2 m3 c1 c2 c3; do run $i; done
s() { /t/sennit "$@" --config /data/dev/m1.toml; }
for i in $(seq 60); do s status 2>/dev/null | grep -q " active " && [ "$(s status | grep -c " up ")" = 3 ] && break; sleep 0.5; done

ssd() { echo /data/dev/$1/disk1; }
hdd() { echo /data/dev/$1/disk2; }
mount_() { mkdir -p /a; /t/sennit mount --config /data/dev/m1.toml --sync /a 2>>/data/mount.log & for i in $(seq 100); do grep -q " /a fuse" /proc/mounts && break; sleep 0.1; done; }


umount_() { umount /a 2>/dev/null || umount -l /a; while grep -q " /a fuse" /proc/mounts; do sleep 0.1; done; }
# chunks SERVER: how many are on its ssd and on its hdd
chunks() { s server list | awk -v d1="$(ssd $1)" -v d2="$(hdd $1)" '{for(i=1;i<=NF;i++){if($i==d1)a=$(i+5);if($i==d2)b=$(i+5)}} END{print a+0, b+0}'; }
all() { for i in c1 c2 c3; do chunks $i; done | awk '{a+=$1;b+=$2} END{print a, b}'; }
# waits SECONDS WHAT COMMAND WANT
waits() { for i in $(seq $(($1*2))); do [ "$(eval "$3")" = "$4" ] && break; sleep 0.5; done; is "$2" "$(eval "$3")" "$4"; }
line() { s status | sed -n "s/^$1 *//p"; }

for i in c1 c2 c3; do s server tag $i $(ssd $i) ssd; s server tag $i $(hdd $i) hdd; done
s server tag c1 dc=mel rack=1; s server tag c2 dc=mel rack=2; s server tag c3 dc=syd rack=1
is "tags in the list" "$(s server list | grep "$(ssd c1)" | grep -c "dc=mel rack=1 ssd")" 1
s bucket create --copies "2 nvme" nope 2>err && echo "FAIL took an unknown tag" && fails=1
is "an unknown tag is refused" "$(grep -c "There are: dc=mel, dc=syd, hdd, rack=1, rack=2, ssd" err)" 1

s bucket create --copies "2 ssd" bkt
mount_
cat >work.py <<'P'
import hashlib, os, sys
done = {}
def write(name, size):
    b = os.urandom(size)
    with open("/a/bkt/" + name, "wb") as f: f.write(b)
    with open("/data/sums", "a") as f: f.write(name + " " + hashlib.sha256(b).hexdigest() + "\n")
def check(name, h):
    with open("/a/bkt/" + name, "rb") as f: return hashlib.sha256(f.read()).hexdigest() == h
if sys.argv[1] == "fill":
    for i in range(int(sys.argv[3])): write(f"{sys.argv[2]}{i}", 200000)
elif sys.argv[1] == "loop":
    n = 0
    while not os.path.exists("/data/stop") and n < 2000:
        try: write(f"loop{n}", 50000); n += 1
        except OSError as e: print("loop", e, flush=True)
else:
    l = [x.split() for x in open("/data/sums")]
    l = [x for x in l if x[0].startswith(sys.argv[2])]
    print(len(l), sum(not check(*x) for x in l))
P
python3 work.py fill f 300
waits 20 "written to ssd only" all "600 0"
is "and not moved there after" "$(s status | grep -c "at the wrong place")" 0

s bucket copies bkt "3 hdd"
waits 60 "moved to hdd, with a copy more" all "0 900"
waits 20 "status has none at the wrong place" "line 'at the wrong place' | cut -d' ' -f1" 0
s bucket copies bkt "1 dc=mel+ssd, 1 dc=syd"
waits 60 "one in each place" "echo \$(( \$(chunks c1 | cut -d' ' -f1) + \$(chunks c2 | cut -d' ' -f1) )) \$(chunks c3 | awk '{print \$1+\$2}')" "300 300"

# Killed while they move.
rm -f stop; python3 work.py loop >loop.out 2>&1 & loop=$!
s bucket copies bkt "2 ssd"
sleep 1; a=$(s status | awk '$3=="active"{print $1}'); stop $a -KILL; echo "note killed $a: $(all)"
sleep 6; run $a; s bucket copies bkt "3 hdd"; sleep 3; stop c2 -KILL; echo "note killed c2: $(all)"; sleep 3; run c2
sleep 5; touch stop; wait $loop; is "no write failed" "$(cat loop.out)" ""
n=$(grep -c . sums)
waits 90 "all on hdd after the kills" all "0 $((3*n))"
umount_; mount_
is "all content is right" "$(python3 work.py check "")" "$n 0"

# Copies share a server if it is the only one, and part when another comes.
s server tag c1 only
s bucket copies bkt "2 only"
waits 90 "both copies on the one server" "chunks c1" "$n $n"
# Copies that c2 had just made when it was killed are in no record. They go after
# leftover_wait.
waits 90 "nothing elsewhere" all "$n $n"
waits 20 "status says so" "line 'on one server' | cut -d' ' -f1" $n
s server tag c2 $(ssd c2) only
waits 90 "apart once there are two" "echo \$(chunks c1 | awk '{print \$1+\$2}') \$(chunks c2)" "$n $n 0"

# Idle ones go to hdd, and come back when they are read.
s bucket copies bkt "2 ssd"
waits 90 "back on ssd" all "$((2*n)) 0"
s bucket copies bkt --idle-copies "3 hdd" --idle-after 30s --wake-within 1m
is "the rule is shown" "$(s bucket list | grep -c "2 ssd.*3 hdd after 30s")" 1
sleep 10; is "none is idle yet" "$(all)" "$((2*n)) 0"
for i in 1 2 3; do umount_; mount_; python3 work.py check f1 >/dev/null; sleep 9; done
k=$(grep -c "^f1" sums)
for i in $(seq 20); do umount_; mount_; python3 work.py check f1 >/dev/null; [ "$(all)" = "$((2*k)) $((3*(n-k)))" ] && break; sleep 4; done
is "only what is read stayed on ssd" "$(all)" "$((2*k)) $((3*(n-k)))"
for i in 1 2; do umount_; mount_; python3 work.py check f2 >/dev/null; sleep 11; done
j=$(grep -c "^f2" sums)
back() { [ "$(all | cut -d' ' -f1)" -ge $((2*j)) ] && echo yes; }
waits 15 "what is read twice comes back" back yes
s bucket copies bkt --idle-copies none
waits 60 "all on ssd without the rule" all "$((2*n)) 0"

# A disk is emptied within the rule.
s server drain --yes c1 $(ssd c1)
waits 60 "emptied to the others' ssd" "echo \$(chunks c1) \$(all)" "0 0 $((2*n)) 0"
umount_; mount_
is "all content is right at the end" "$(python3 work.py check "")" "$n 0"
s master check >/dev/null 2>&1 && echo "ok the masters agree" || true
grep -hE "level=ERROR|panic" dev/*.log | head -5
[ $fails = 0 ] || for i in m1 m2 m3; do tail -n 5 dev/$i.log; done
exit $fails
