#!/bin/sh
# Locks between two mounts, with a real cluster in a container of its own: only
# one has a lock at a time, also while the active master is killed, and one
# whose mount was killed is free again.
#   test/locks.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-locks-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/locks.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 280 docker run --rm --privileged --memory 4g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/locks.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q python3 procps
cd /data
/t/sennit dev --dir /data/dev --chunks 3 --disks 1 --s3 0 --nfs 0 >dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
kill $dev; wait $dev || true # it only made the configurations
# The keys went with the data of the masters. The cluster key works for all.
sed -i 's|^key_file = .*|cluster_key_file = "/data/dev/cluster.key"|' dev/c?.toml
rm -rf dev/m?/ dev/c?/
for i in m1 m2 m3 c1 c2 c3; do /t/sennit run --config /data/dev/$i.toml >>/data/dev/$i.log 2>&1 & done
s() { /t/sennit "$@" --config /data/dev/m1.toml; }
for i in $(seq 60); do s status 2>/dev/null | grep -q " active " && [ "$(s status | grep -c " up ")" = 3 ] && break; sleep 0.5; done
s bucket create b >/dev/null 2>&1 || s bucket create locks >/dev/null
mkdir /a /b
for x in a b; do /t/sennit mount --config /data/dev/m1.toml /$x >/data/$x.log 2>&1 & eval "$x=$!"; done
for x in a b; do for i in $(seq 100); do grep -q " /$x fuse" /proc/mounts && break; sleep 0.1; done; done
d=locks; [ -d /a/b ] && d=b

cat >count.py <<'P'
# Adds 1 to a number in a file, under a lock, for some seconds.
import fcntl, os, sys, time
path, kind, secs = sys.argv[1], sys.argv[2], float(sys.argv[3])
n, slow, end = 0, 0, time.time() + secs
f = os.open(path, os.O_RDWR | os.O_CREAT, 0o666)
while time.time() < end:
    t = time.time()
    (fcntl.flock if kind == "flock" else fcntl.lockf)(f, fcntl.LOCK_EX)
    slow = max(slow, time.time() - t)
    was = int(os.pread(f, 20, 0) or b"0")
    os.pwrite(f, b"%d" % (was + 1), 0)
    n += 1
    (fcntl.flock if kind == "flock" else fcntl.lockf)(f, fcntl.LOCK_UN)
print(n, "%.1f" % slow)
P
count() { # name, kind, seconds, what to do meanwhile
	for x in a a b b; do python3 count.py /$x/$d/$1 $2 $3 >>$1.out & p="${p:-} $!"; done
	$4; wait $p; p=
	is "$1: each of the $(awk '{n+=$1} END {print n}' $1.out) additions counted" "$(cat /a/$d/$1)" "$(awk '{n+=$1} END {print n}' $1.out)"
	is "$1: all four had turns" "$(awk '$1>0' $1.out | wc -l | tr -d ' ')" 4
	echo "note $1: longest wait $(awk '$2>m {m=$2} END {print m}' $1.out) s"
}
killactive() {
	sleep 4; m=$(s status | awk '/ active /{print $1}'); echo "note killing $m, the active master"
	pkill -9 -f "dev/$m.toml"; sleep 1
	/t/sennit run --config /data/dev/$m.toml >>/data/dev/$m.log 2>&1 &
}
# The first time a lock goes from one mount to the other, each time with a new
# file: the kernel of the second has it as empty.
bad=0
for n in $(seq 40); do
	for x in a a b b; do python3 count.py /$x/$d/new$n fcntl 0.3 >>new$n.out & p="${p:-} $!"; done
	wait $p; p=
	[ "$(cat /a/$d/new$n)" = "$(awk '{n+=$1} END {print n}' new$n.out)" ] || bad=$((bad+1))
done
is "additions counted in 40 new files, files where not" $bad 0
count flock flock 6 :
count fcntl fcntl 6 :
count failover flock 18 killactive

# One that is held by a mount that dies.
python3 -c "
import fcntl, time
f = open('/a/$d/held', 'w'); fcntl.flock(f, fcntl.LOCK_EX); print('has it', flush=True); time.sleep(300)" >held.out 2>&1 &
for i in $(seq 50); do grep -q has held.out && break; sleep 0.1; done
touch /b/$d/held
is "one on the other mount doesn't get it" "$(python3 -c "
import fcntl
try: fcntl.flock(open('/b/$d/held'), fcntl.LOCK_EX | fcntl.LOCK_NB); print('got it')
except BlockingIOError: print('taken')")" taken
kill -9 $a
echo "note after its mount was killed, free in $(timeout 120 python3 -c "
import fcntl, time
t = time.time(); fcntl.flock(open('/b/$d/held'), fcntl.LOCK_EX); print('%.0f' % (time.time() - t))" || echo "NEVER") s"
is "then the other gets it" "$(python3 -c "
import fcntl
fcntl.flock(open('/b/$d/held'), fcntl.LOCK_EX | fcntl.LOCK_NB); print('got it')" 2>&1 | tail -1)" "got it"
umount -l /a /b 2>/dev/null || true
exit $fails
