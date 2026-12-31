#!/bin/sh
# Chunks moving between disks, with a real cluster in a container of its own: a
# server is added, a disk is added, a limit is shrunk and a disk is drained,
# while files are written and read, and the active master and a chunk server
# are killed meanwhile. All content is read back at the end.
#   test/balance.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-balance-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/balance.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 400 docker run --rm --privileged --memory 6g --cpus 4 --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/balance.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q python3 coreutils procps
cd /data
/t/sennit dev --dir /data/dev --chunks 3 --disks 1 --s3 0 --nfs 0 >dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
kill $dev; wait $dev || true # it only made the configurations
# The keys went with the data of the masters. The cluster key works for all.
sed -i 's|^key_file = .*|cluster_key_file = "/data/dev/cluster.key"|' dev/c?.toml
rm -rf dev/m?/ dev/c?/
for i in m1 m2 m3; do sed -i -E '/^ *(down_wait|scan_every|delete_wait|unused_time|balance_mbps) /d; s/^\[master\]/[master]\ndown_wait = "20s"\nscan_every = "5s"\ndelete_wait = "5s"\nunused_time = "5s"\nbalance_mbps = 30/' dev/$i.toml; done
disks() { sed -i "s|^ *disks = .*|disks = [$2]|" dev/$1.toml; }
disks c1 '"/data/dev/c1/disk1=1GB"'; disks c2 '"/data/dev/c2/disk1=2GB"'; disks c3 '"/data/dev/c3/disk1=1GB"'
run() { /t/sennit run --config /data/dev/$1.toml >>/data/dev/$1.log 2>&1 & }
# The mount has m1's configuration too: only what "run" started is stopped.
stop() { pkill ${2:--TERM} -f "run --config /data/dev/$1.toml" || true; while pgrep -f "run --config /data/dev/$1.toml" >/dev/null; do sleep 0.1; done; }
for i in m1 m2 m3 c1 c2 c3; do run $i; done
s() { /t/sennit "$@" --config /data/dev/m1.toml; }
for i in $(seq 60); do s status 2>/dev/null | grep -q " active " && [ "$(s status | grep -c " up ")" = 3 ] && break; sleep 0.5; done
s bucket create --copies 2 bkt
mount_() { mkdir -p /a; /t/sennit mount --config /data/dev/m1.toml --sync /a 2>>/data/mount.log & for i in $(seq 100); do grep -q " /a fuse" /proc/mounts && break; sleep 0.1; done; }
mount_

# Writes files and reads them back, until there is a file "stop".
cat >work.py <<'P'
import hashlib, os, random, sys, time
done, errors, n = {}, 0, 0
def write(name, size):
    b = os.urandom(size)
    with open("/a/bkt/" + name, "wb") as f: f.write(b)
    done[name] = hashlib.sha256(b).hexdigest()
    with open("/data/sums", "a") as f: f.write(name + " " + done[name] + "\n")
def check(name):
    global errors
    try:
        fd = os.open("/a/bkt/" + name, os.O_RDONLY)
        os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
        with os.fdopen(fd, "rb") as f: ok = hashlib.sha256(f.read()).hexdigest() == done[name]
    except OSError as e:
        ok = False; print(name, e, file=sys.stderr)
    if not ok: errors += 1; print("bad", name, file=sys.stderr)
if sys.argv[1] == "fill":
    for i in range(300): write(f"f{i}", 1000000)
    sys.exit()
for line in open("/data/sums"):
    name, h = line.split(); done[name] = h
if sys.argv[1] == "all":
    for name in done: check(name)
    print(len(done), errors)
    sys.exit()
while not os.path.exists("/data/stop"):
    try:
        if n < 250: write(f"w{n}", random.randrange(1000, 300000)); n += 1
    except OSError as e:
        errors += 1; print("write", e, file=sys.stderr)
    check(random.choice(list(done)))
    time.sleep(0.2)
print(n, errors)
P
python3 work.py fill
python3 work.py work >work.out 2>work.err & work=$!

# Each disk's fill in percent against its limit, then whether all are within 6
# points of them together.
cat >fill.py <<'P'
import re, subprocess, sys
out = subprocess.run(["/t/sennit", "status", "--config", "/data/dev/m1.toml"], capture_output=True, text=True).stdout
limits = dict(a.split("=") for a in sys.argv[1:])
unit = {"B": 1, "KiB": 1 << 10, "MiB": 1 << 20, "GiB": 1 << 30}
d = {}
for l in out.splitlines():
    m = re.match(r"(c\d)\s+\S+\s+up.*?/data/dev/c\d/(disk\d)\s+\d+%\s+([\d.]+) (\S+)\s+([\d.]+) (\S+)\s+(\d+)\b", l)
    if m: d[m[1] + "/" + m[2]] = (float(limits.get(m[1] + "/" + m[2], 0)) * 1e9, float(m[5]) * unit[m[6]], int(m[7]))
want = {k: v for k, v in d.items() if v[0]}
if len(want) != len(limits): print("disks missing", out); sys.exit(1)
mean = sum(t - f for t, f, _ in want.values()) / sum(t for t, _, _ in want.values())
pct = {k: 100 * (t - f) / t for k, (t, f, _) in want.items()}
even = all(abs(p - 100 * mean) <= 6 for p in pct.values()) and "nothing to move" in out
print(" ".join(f"{k}={p:.0f}%:{want[k][2]}" for k, p in sorted(pct.items())), f"mean={100*mean:.0f}%")
sys.exit(0 if even else 1)
P
moved() { s status | sed -n 's/^evening out disks.*[( ]\([0-9]*\) moved.*/\1/p'; }
left() { s status | grep "^evening out disks" | sed 's/  */ /g'; }
# Waits until the disks named, with their limits in GB, are even.
evened() { # what, limits...
	what=$1; shift; r=waiting
	for i in $(seq 90); do if r=$(python3 fill.py "$@"); then echo "note after $((i)) s: $r"; is "$what" even even; return; fi; sleep 1; done
	echo "note $r"; s status; tail -5 dev/m?.log; is "$what" uneven even
}
moving() { for i in $(seq 100); do s status 2>/dev/null | grep -q "moving chunks" && return; sleep 0.2; done; echo "note never seen moving"; }
active() { s status | awk '$3 == "active" {print $1}'; }

evened "three servers, one twice the size" c1/disk1=1 c2/disk1=2 c3/disk1=1

# A server is added. The active master is killed while chunks move to it.
sed 's/c1/c4/g' dev/c1.toml >dev/c4.toml
port=$(sed -n 's/^listen = "127.0.0.1:\([0-9]*\)"/\1/p' dev/c3.toml); sed -i "s/^listen = .*/listen = \"127.0.0.1:$((port + 20))\"/" dev/c4.toml
run c4; moving
a=$(active); echo "note killing $a: $(left)"; stop $a -KILL; sleep 3; run $a
evened "a server added, the master killed" c1/disk1=1 c2/disk1=2 c3/disk1=1 c4/disk1=1
before=$(moved); sleep 12; is "it stops" "$(moved)" "$before"

# A disk is added, and its server killed while it receives.
disks c1 '"/data/dev/c1/disk1=1GB", "/data/dev/c1/disk2=2GB"'; stop c1; run c1
moving; sleep 1; echo "note killing c1: $(left)"; stop c1 -KILL; sleep 2; run c1
evened "a disk added, its server killed" c1/disk1=1 c1/disk2=2 c2/disk1=2 c3/disk1=1 c4/disk1=1

disks c2 '"/data/dev/c2/disk1=1GB"'; stop c2; run c2
evened "a limit shrunk" c1/disk1=1 c1/disk2=2 c2/disk1=1 c3/disk1=1 c4/disk1=1

s server drain c1 /data/dev/c1/disk1 --yes
a=$(active); echo "note killing $a while draining"; stop $a -KILL; sleep 2; run $a
for i in $(seq 90); do s status 2>/dev/null | grep -q "draining c1 /data/dev/c1/disk1 *nothing there is needed" && break; sleep 1; done
is "a disk drained" "$(s status | grep -c 'draining c1 /data/dev/c1/disk1 *nothing there is needed')" 1
sleep 8; is "nothing is on it once what was condemned is deleted" "$(s status | awk '/^c1 .*c1\/disk1/ {print $NF}')" 0
# It is taken away.
disks c1 '"/data/dev/c1/disk2=2GB"'; stop c1; run c1
evened "without it" c1/disk2=2 c2/disk1=1 c3/disk1=1 c4/disk1=1

# Even enough to be left alone, until it is asked for.
before=$(moved); s server balance
for i in $(seq 60); do s status | grep -q "nothing to move" && break; sleep 1; done
python3 fill.py c1/disk2=2 c2/disk1=1 c3/disk1=1 c4/disk1=1 | sed "s/^/note asked for, $(($(moved) - before)) moved: /"
is "evened out when asked" "$(s status | grep -c "nothing to move")" 1

touch stop; wait $work
read -r written errors <work.out
echo "note $written files written and read back meanwhile"
is "no write or read failed meanwhile" "$errors" 0 || head -20 work.err
umount /a; sleep 1; echo 3 >/proc/sys/vm/drop_caches; mount_
is "all content is as written, read anew" "$(python3 work.py all 2>all.err)" "$((300 + written)) 0"
sleep 8
is "none is lost, too many or too few" "$(s status | awk '/too few|too many|no copy/ {print $NF}' | tr '\n' ' ')" "0 0 0 "
s status
[ $fails = 0 ] || { tail -20 work.err; grep -hE "WARN|ERROR|moved chunks" dev/*.log | sort | tail -30; tail -5 mount.log; }
exit $fails
