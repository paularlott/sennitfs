#!/bin/sh
# Times small synced writes, SQLite and MariaDB on a mount. All in one container,
# with a delay added to each packet, as between machines: without one the round
# trips, which are most of it, don't show.
#   test/sync.sh [STEP...]    fsync eight wal delete alone maria maria16, or all
# SENNIT is a binary to use instead of building one, DELAY the delay (0.2ms),
# SECS how long each takes (3), TIMES=1 shows what the mount asked for and how
# long that took, IMAGE is one that has the packages, MOUNT more flags for the
# mount, CHUNK a bucket with chunks of that size, CPUS which to use (0-7).
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-sync-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	if [ -n "${SENNIT:-}" ]; then cp "$SENNIT" "$tmp/sennit"; else
		CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/sync.sh "$tmp/"
	docker run --rm --privileged --cpuset-cpus "${CPUS:-0-7}" --memory 6g --name $name -v "$tmp:/t:ro" -v /data -e DELAY="${DELAY:-0.2ms}" -e SECS="${SECS:-3}" \
		-e TIMES="${TIMES:-}" -e MOUNT="${MOUNT:-}" -e CHUNK="${CHUNK:-}" "${IMAGE:-alpine:latest}" sh /t/sync.sh inside "$@"
	exit
fi
shift; [ $# -gt 0 ] || set -- fsync eight wal delete alone maria maria16
command -v fio >/dev/null && command -v mariadbd >/dev/null && command -v tc >/dev/null || apk add -q procps iproute2-tc python3 coreutils fio mariadb mariadb-client
/t/sennit dev --dir /data/dev >/data/out 2>&1 &
for i in $(seq 100); do grep -q "is running" /data/out && break; sleep 0.3; done
grep -q "is running" /data/out || { cat /data/out; exit 1; }
# From here on without "sennit dev", which ends all when one ends.
pkill -f "sennit dev" || true; while pgrep -f "sennit (dev|run)" >/dev/null; do sleep 0.1; done
for i in m1 m2 m3 c1 c2 c3 c4; do /t/sennit run --config /data/dev/$i.toml >>/data/dev/$i.log 2>&1 & done
for i in $(seq 100); do /t/sennit status --config /data/dev/admin.toml 2>/dev/null | grep -q "looked through [0-9n]" && break; sleep 0.3; done
b=demo
[ -z "$CHUNK" ] || { b=small; /t/sennit bucket create --config /data/dev/m1.toml --chunk-size $CHUNK small >/dev/null; }
d=/mnt/a; mkdir -p $d
SENNIT_TIMES=/data/times /t/sennit mount --config /data/dev/m1.toml --path $b $MOUNT $d 2>>/data/mount.log & mnt=$!
for i in $(seq 50); do grep -q " $d fuse" /proc/mounts && break; sleep 0.1; done
grep -q " $d fuse" /proc/mounts || { cat /data/mount.log; exit 1; }
cat >/lite.py <<'P'
import sqlite3, sys, time
c = sqlite3.connect(sys.argv[1], isolation_level=None)
if len(sys.argv) > 4: c.execute("pragma locking_mode=exclusive")
c.execute("pragma journal_mode=" + sys.argv[2]); c.execute("pragma synchronous=full")
c.execute("create table if not exists t(id integer primary key, v text)")
end, n = time.time() + float(sys.argv[3]), 0
while time.time() < end:
    c.execute("insert into t(v) values(?)", ("x" * 200,)); n += 1
print(round(n / float(sys.argv[3])))
P
job() {
	fio --name=x --directory=$d --filename=f --size=256m --bs=4k --time_based --runtime=$SECS --ioengine=psync --output-format=json --group_reporting --rw=randwrite --fsync=1 "$@" >/fio.json
	python3 -c "import json;j=json.load(open('/fio.json'))['jobs'][0];print(round(j['write']['iops']))"
}
slap() {
	t=$(mariadb-slap -S /run/mysqld/s --create-schema=a --no-drop --concurrency=$1 --number-of-queries=$2 \
		--query="insert into a.t(v,k) values(repeat('x',150), rand()*1000000)" --csv | cut -d, -f3)
	python3 -c "print(round($2/$t))"
}
fio --name=x --directory=$d --filename=f --size=256m --bs=1m --rw=write --end_fsync=1 >/dev/null
sync -f $d
case " $* " in *" maria"*)
	mkdir -p /run/mysqld $d/my; chown mysql /run/mysqld $d/my
	mariadb-install-db --user=mysql --datadir=$d/my --skip-test-db >/dev/null 2>&1
	mariadbd --no-defaults --user=mysql --datadir=$d/my --socket=/run/mysqld/s --skip-networking --innodb-buffer-pool-size=64M >/data/my.log 2>&1 & my=$!
	for i in $(seq 100); do mariadb-admin -S /run/mysqld/s ping >/dev/null 2>&1 && break; sleep 0.2; done
	mariadb -S /run/mysqld/s -e "create database a; create table a.t(id bigint auto_increment primary key, v varchar(200), k int, key(k)) engine=innodb";;
esac
tc qdisc add dev lo root netem delay $DELAY
# In a virtual machine whose processors sleep, a timer can be 2 ms late, ten
# times the delay. These keep them awake, and give way to anything else at once.
python3 -c '
import ctypes, os
c, p = ctypes.CDLL(None), (ctypes.c_int * 1)(0)
for n in os.sched_getaffinity(0):
    if os.fork() == 0:
        if c.syscall(119 if os.uname().machine == "aarch64" else 144, 0, 5, p): os._exit(1) # SCHED_IDLE
        os.sched_setaffinity(0, {n})
        while True: os.sched_yield()
'
python3 -c '
import socket, threading, time
a = socket.create_server(("127.0.0.1", 9999))
def echo():
    c = a.accept()[0]
    while b := c.recv(9): c.send(b)
threading.Thread(target=echo, daemon=True).start()
c = socket.create_connection(("127.0.0.1", 9999)); t = time.time()
for i in range(500): c.send(b"x"); c.recv(9)
print("a round trip takes %.2f ms" % ((time.time() - t) * 2))
'
for s; do
	[ -z "$TIMES" ] || { sleep 1; kill -USR1 $mnt; sleep 0.3; }
	case $s in
	fsync) r=$(job);;
	eight) r=$(job --numjobs=8);;
	wal|delete) r=$(python3 /lite.py $d/$s.db $s $SECS);;
	alone) r=$(python3 /lite.py $d/$s.db wal $SECS alone);;
	maria) r=$(slap 1 $((SECS * 300)));;
	maria16) r=$(slap 16 $((SECS * 2000)));;
	esac
	echo "$s $r"
	[ -z "$TIMES" ] || { rm -f /data/times; kill -USR1 $mnt; sleep 0.3; sed 's/^/  /' /data/times; }
done
grep -E "WARN|ERROR" /data/mount.log | cut -c1-200 | head -5 || true
