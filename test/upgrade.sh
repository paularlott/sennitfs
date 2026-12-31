#!/bin/sh
# Three machines, each with a master and a chunk server, get another version one
# after another while programs work on a mount: nothing fails, nobody waits for
# long, and all that was acknowledged is there. All in one container, each machine
# an address.
#   test/upgrade.sh [OLD]     OLD is the binary to come from. Else it goes from this version to one that says
#                             it is the next
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-upgrade-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	export CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}')
	v=$(sed -n 's/^var Version = "0\.\([0-9]*\)\..*/\1/p' internal/version/version.go)
	if [ -n "${1:-}" ]; then
		cp "$1" "$tmp/old"; go build -o "$tmp/sennit" ./cmd/sennit
	else
		go build -o "$tmp/old" ./cmd/sennit
		go build -ldflags "-X github.com/paularlott/sennitfs/internal/version.Version=0.$((v + 1)).0" -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/upgrade.sh "$tmp/"; chmod 755 "$tmp" "$tmp"/sennit*
	timeout 290 docker run --rm --privileged --cpus 4 --memory 4g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/upgrade.sh inside
	exit
fi

MOST=${MOST:-0.8} # seconds that anything may wait
fails=0
apk add -q python3 coreutils procps iproute2
cd /data
old=/t/old; [ -f $old ] || old=/t/sennit
echo "from $($old --version) to $(/t/sennit --version)"
/t/sennit key cluster >key
for i in 1 2 3 4; do ip addr add 10.9.0.$i/32 dev lo; done
ms='"n1=10.9.0.1:7000", "n2=10.9.0.2:7000", "n3=10.9.0.3:7000"'
for i in 1 2 3; do
	mkdir -p n$i/disk
	cat >n$i.toml <<-T
	name = "n$i"
	cluster_key_file = "key"
	masters = [$ms]
	data = "n$i"
	listen = "10.9.0.$i:7000"
	[master]
	[chunks]
	disks = ["n$i/disk"]
	T
done
run() { $2 run --config n$1.toml >>n$1.log 2>&1 & echo $! >n$1.pid; }
s() { timeout 20 /t/sennit "$@" --config n1.toml; }
healthy() { s status >st 2>/dev/null && [ "$(grep -cE ' (active|following) ' st)" = 3 ] && [ "$(grep -c ' up ' st)" = 3 ] && [ "$(awk '/^too few copies/ {print $NF}' st)" = 0 ]; }
wait_ok() { for i in $(seq 120); do healthy && return; sleep 0.5; done; echo "FAIL $1: not healthy in 60 s"; fails=1; cat st; }
for i in 1 2 3; do run $i $old; done
wait_ok "at first"
s bucket create files >/dev/null
mkdir /a; $old mount --config n1.toml /a >mount.log 2>&1 &
for i in $(seq 100); do grep -q " /a fuse" /proc/mounts && break; sleep 0.1; done

cat >load.py <<'P'
import os, random, sqlite3, sys, threading, time
end, most = "/data/enough", float(sys.argv[1])
waits, errors, count = {}, [], {}
def timed(what, fn):
    t = time.time()
    try:
        r = fn()
    except Exception as e:
        errors.append(f"{what} at {time.strftime('%X')} after {time.time()-t:.1f} s: {e!r}"); time.sleep(.1); return None
    d = time.time() - t
    waits.setdefault(what, []).append((d, time.strftime('%X'))); return r
def loop(fn):
    def go():
        n = 0
        while not os.path.exists(end): fn(n); n += 1
    t = threading.Thread(target=go); t.start(); return t
os.makedirs("/a/files/s", exist_ok=True)
block = os.urandom(8 << 20); open("/a/files/big", "wb").write(block * 8); fd = os.open("/a/files/big", os.O_RDWR)
made = {}
def small(n):
    data = os.urandom(random.randrange(1, 20000))
    def fn():
        with open(f"/a/files/s/{n}", "wb") as f: f.write(data); f.flush(); os.fsync(f.fileno())
        return True
    if timed("make a file, synced", fn): made[n] = data
    time.sleep(.005)
own = {}
def change(n):
    at = random.randrange(4096, 16384) * 4096; data = os.urandom(4096)
    def fn(): os.pwrite(fd, data, at); os.fdatasync(fd); return True
    own[at] = data if timed("change 4 KB, synced", fn) else None
def read(n):
    at = random.randrange(0, 4096) * 4096
    os.posix_fadvise(fd, at, 4096, os.POSIX_FADV_DONTNEED)
    r = timed("read 4 KB", lambda: os.pread(fd, 4096, at))
    if r is not None and r != block[at % len(block):][:4096]: errors.append("read something else")
    time.sleep(.001)
def ls(n): timed("list the bucket", lambda: os.listdir("/a/files")); time.sleep(.01)
db = "/a/files/db"; c = sqlite3.connect(db, timeout=60); c.execute("pragma journal_mode=wal"); c.execute("create table t(n)"); c.commit(); c.close()
rows = []
def sql(n):
    if not hasattr(local, "c"): local.c = sqlite3.connect(db, timeout=60, isolation_level=None)
    if timed("SQLite insert", lambda: local.c.execute("insert into t values(?)", (n,)) and True): rows.append(n)
local = threading.local()
for t in [loop(f) for f in (small, change, read, ls, sql)]: t.join()
for what, l in sorted(waits.items()):
    l.sort(); d, at = l[-1]
    print(f"{'ok' if d <= most else 'FAIL'} {what}: {len(l)} times, half in {l[len(l)//2][0]*1000:.1f} ms, the longest {d:.2f} s at {at}, {sum(x > .2 for x, _ in l)} over 0.2 s")
print("ok nothing failed" if not errors else f"FAIL {len(errors)} errors: " + "; ".join(errors[:5]))
os.system("echo 3 >/proc/sys/vm/drop_caches")
bad = sum(open(f"/a/files/s/{n}", "rb").read() != d for n, d in made.items()) + sum(d is not None and os.pread(fd, 4096, at) != d for at, d in own.items())
got = {r[0] for r in sqlite3.connect(db).execute("select n from t")}
print(f"{'ok' if not bad and set(rows) <= got else 'FAIL'} all of {len(made)} files, {len(own)} changes and {len(rows)} rows are right ({bad} wrong)")
P
python3 load.py $MOST >load.log 2>&1 & load=$!
sleep 5
for i in 1 2 3; do
	was=$(awk '$3 == "active" {print $1}' st)
	at=$(date +%X); b=$(date +%s%N); kill -TERM $(cat n$i.pid); wait $(cat n$i.pid) 2>/dev/null || true
	e=$(date +%s%N); run $i /t/sennit
	echo "n$i (active: $was) stopped at $at in $(((e - b) / 1000000)) ms"
	sleep 2; wait_ok "after n$i"; sleep 3
done
# The mount still is of the old version, and goes on.
for i in $(seq 20); do s status >st; grep -q "^UPGRADE" st || break; [ $i = 20 ] && { echo "FAIL still not complete: $(grep ^UPGRADE st)"; fails=1; }; sleep 0.5; done
[ "$($old --version | cut -d. -f2)" = "$(/t/sennit --version | cut -d. -f2)" ] || { grep -q "^OTHER VERSION" st && echo "ok it says that the mount is older"; } || { echo "FAIL the mount's version isn't told"; fails=1; }
grep -qh "all masters and chunk servers have this version" n?.log && echo "ok the cluster is at the new version" || { echo "FAIL the cluster isn't at the new version"; fails=1; }
# A master with the old one is refused by its own data.
kill $(cat n1.pid); wait $(cat n1.pid) 2>/dev/null || true
if [ $old = /t/old ] && [ "$($old --version | cut -d. -f2)" != "$(/t/sennit --version | cut -d. -f2)" ]; then
	timeout 5 $old run --config n1.toml 2>&1 | grep -q "going back isn't possible" && echo "ok the old version refuses the new one's data" || { echo "FAIL the old version started again"; fails=1; }
fi
run 1 /t/sennit; wait_ok "after n1 again"
touch enough; wait $load || fails=1
cat load.log; ! grep -q "^FAIL\|Traceback" load.log || fails=1
[ $fails = 0 ] || { grep -hE "WARN|ERROR" n?.log mount.log | cut -c1-220 | tail -20; }
exit $fails
