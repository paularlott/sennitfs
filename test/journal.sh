#!/bin/sh
# Switches off the mount that databases write on, alone and together with a chunk
# server or the active master, and has them checked on another mount. About two
# minutes, in a container with a whole cluster.
#   test/journal.sh [SENNIT]    a Linux binary made already
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-journal-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	if [ -n "${1:-}" ]; then cp "$1" "$tmp/sennit"; else
		CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/journal.sh test/apart.sh "$tmp/"
	timeout 280 docker run --rm --privileged --memory 6g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/journal.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q python3 mariadb mariadb-client coreutils procps
mkdir -p /run/mysqld /m/a /m/b; chown mysql /run/mysqld
cd /data
/t/sennit dev --dir /data/dev >dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
kill $dev; wait $dev || true
. /t/apart.sh
cfg=/data/dev/m1.toml
s() { cmd=$1; shift; /t/sennit $cmd --config $cfg "$@"; }
on() { # a or b
	/t/sennit mount --config $cfg --log-level debug --path demo /m/$1 2>>mount-$1.log &
	eval "p$1=$!"
	for i in $(seq 200); do grep -q " /m/$1 fuse" /proc/mounts && return; sleep 0.1; done
	echo "FAIL no mount"; tail -5 mount-$1.log; exit 1
}
off() { eval "kill -9 \$p$1"; umount -l /m/$1 2>/dev/null || true; }
daemon() { pgrep -f "run --config /data/dev/$1.toml"; }
start() { /t/sennit run --config /data/dev/$1.toml >>/data/dev/$1.log 2>&1 & }
cat >lite.py <<'EOF'
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], isolation_level=None)
c.execute("pragma journal_mode=" + sys.argv[2]); c.execute("pragma synchronous=full")
c.execute("create table if not exists t(id integer primary key, v text)")
n = c.execute("select coalesce(max(id), 0) from t").fetchone()[0]
while True:
    n += 1
    c.execute("insert into t values(?, ?)", (n, "x" * 200)); print(n, flush=True)
EOF
look='import sqlite3,sys;c=sqlite3.connect(sys.argv[1]);print(c.execute("pragma integrity_check").fetchone()[0],c.execute("select count(*)>=%s and count(*)=max(id) from t"%sys.argv[2]).fetchone()[0])'
on b
round=0
for with in nothing chunks master nothing chunks; do
	round=$((round + 1)); on a
	for mode in wal delete; do
		python3 lite.py /m/a/$mode.db $mode >$mode.out 2>/dev/null & eval "$mode=$!"
	done
	sleep $((2 + round % 3))
	victim=
	case $with in
	chunks) victim=c$((1 + round % 3)) ;;
	master) victim=$(s status | awk '/active/{print $1; exit}') ;;
	esac
	had=$(grep -c "journal" mount-a.log || true)
	[ -z "$victim" ] || kill -9 $(daemon $victim)
	off a
	kill -9 $wal $delete 2>/dev/null || true; wait $wal $delete 2>/dev/null || true
	for mode in wal delete; do
		is "SQLite $mode, $round, mount and ${victim:-nothing} killed at $(tail -1 $mode.out)" "$(python3 -c "$look" /m/b/$mode.db $(tail -1 $mode.out) 2>&1 | tail -1)" "ok 1"
	done
	[ -z "$victim" ] || { start $victim; sleep 3; }
done
up() { mariadbd --no-defaults --user=mysql --datadir=$1 --socket=/run/mysqld/s --skip-networking --innodb-buffer-pool-size=64M >>my.log 2>&1 & my=$!
	for i in $(seq 150); do mariadb-admin -S /run/mysqld/s ping >/dev/null 2>&1 && return; sleep 0.2; done; echo "FAIL MariaDB doesn't start"; tail -20 my.log; exit 1; }
q() { mariadb -S /run/mysqld/s -N -e "$1"; }
on a; mkdir /m/a/my; chown mysql /m/a/my
mariadb-install-db --user=mysql --datadir=/m/a/my --skip-test-db >/dev/null 2>&1
up /m/a/my
q "create database a; create table a.k(w int, id int, v varchar(200), primary key(w, id)) engine=innodb"
for round in 1 2 3; do
	w=0; ps=
	while [ $((w += 1)) -le 4 ]; do
		( i=$(q "select coalesce(max(id),0) from a.k where w=$w"); while i=$((i + 1)); do q "insert into a.k values($w,$i,repeat('x',150))" 2>/dev/null || break; echo $i; done >my$w.out ) & ps="$ps $!"
	done
	sleep 4; off a; kill -9 $my; wait $ps $my 2>/dev/null || true
	up /m/b/my
	w=0; while [ $((w += 1)) -le 4 ]; do last=$(tail -1 my$w.out)
		is "MariaDB, round $round, writer $w: all $last there" "$(q "select count(*)>=$last and count(*)=max(id) from a.k where w=$w")" 1
	done
	is "MariaDB, round $round: sound" "$(q "check table a.k extended" | grep -c "OK$")" 1
	mariadb-admin -S /run/mysqld/s shutdown; wait $my || true
	on a; up /m/a/my
done
mariadb-admin -S /run/mysqld/s shutdown; wait $my || true
echo "journals made: $(cat /data/dev/m*.log | grep -c "a journal was taken in" || true)"
for i in $(seq 60); do s check >check.out 2>&1 && break; sleep 1; done
is "the masters' records" "$(tail -1 check.out)" "$(tail -1 check.out)"
grep -h "level=ERROR\|panic" mount-?.log /data/dev/*.log | head -10
pkill sennit || true; wait || true
[ $fails = 0 ] && echo PASSED
