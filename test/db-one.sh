#!/bin/sh
# Measures databases and small synced changes in one folder, wherever it is, and
# kills SQLite and MariaDB while they write. As root on Alpine: test/db.sh does it
# on a cluster in a container, and this does on a mount of a real one:
#   docker run --rm -v "$PWD/test:/t:ro" -v /mnt/sennit/BUCKET:/m alpine sh /t/db-one.sh /m/new-folder
# The folder must not exist. It is left there.
set -eu
d=$1; mkdir "$d"
work=$(mktemp -d); cd "$work"
command -v fio >/dev/null && command -v mariadbd >/dev/null || apk add -q fio python3 mariadb mariadb-client coreutils procps
fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
# What the chunk servers wrote, if they run here.
written() { t=0; for p in $(pgrep -f 'sennit.*/c[0-9]*\.toml'); do n=$(awk '/^wchar/{print $2}' /proc/$p/io); t=$((t + n)); done; echo $((t / 1048576)); }
job() { # name, folder, flags
	n=$1 d=$2; shift 2
	w=$(written)
	fio --name=x --directory=$d --filename=f --size=256m --bs=4k --time_based --runtime=5 --ioengine=psync --output-format=json --group_reporting "$@" >fio.json
	echo "$n: $(python3 -c "import json;j=json.load(open('fio.json'))['jobs'][0];print(round(j['write']['iops']+j['read']['iops']),'a second')"), $(($(written) - w)) MB sent to and written by chunk servers"
}
cat >lite.py <<'EOF'
import sqlite3, sys, time
c = sqlite3.connect(sys.argv[1], isolation_level=None)
if len(sys.argv) > 5: c.execute("pragma locking_mode=exclusive")
c.execute("pragma journal_mode=" + sys.argv[2]); c.execute("pragma synchronous=full")
c.execute("create table if not exists t(id integer primary key, v text)")
end, n = time.time() + float(sys.argv[3]), 0
while time.time() < end:
    c.execute("insert into t(v) values(?)", ("x" * 200,)); n += 1
    if len(sys.argv) == 5: print(n, flush=True)
if len(sys.argv) != 5: print(round(n / float(sys.argv[3])))
EOF
mkdir -p /run/mysqld; chown mysql /run/mysqld
fio --name=x --directory=$d --filename=f --size=256m --bs=1m --rw=write --end_fsync=1 >/dev/null
job "4 KB, each synced" $d --rw=randwrite --fsync=1
job "the same, 8 at once" $d --rw=randwrite --fsync=1 --numjobs=8
job "random reads" $d --rw=randread --direct=1 --numjobs=4
echo "SQLite, WAL: $(python3 lite.py $d/w.db wal 3) a second; DELETE: $(python3 lite.py $d/d.db delete 3); WAL for one program alone, without locks each time: $(python3 lite.py $d/e.db wal 3 no alone)"
python3 lite.py $d/k.db wal 60 say >k.out & p=$!
sleep 2; kill -9 $p; wait $p 2>/dev/null || true
is "SQLite killed: sound" "$(python3 -c "import sqlite3;print(sqlite3.connect('$d/k.db').execute('pragma integrity_check').fetchone()[0])")" ok
is "SQLite killed: all there" "$(python3 -c "import sqlite3;print(sqlite3.connect('$d/k.db').execute('select count(*) from t').fetchone()[0] >= $(tail -1 k.out))")" True
mkdir $d/my; chown mysql $d/my
mariadb-install-db --user=mysql --datadir=$d/my --skip-test-db >/dev/null 2>&1
up() { mariadbd --no-defaults --user=mysql --datadir=$d/my --socket=/run/mysqld/s --skip-networking --innodb-buffer-pool-size=64M >>my.log 2>&1 & my=$!
	for i in $(seq 150); do mariadb-admin -S /run/mysqld/s ping >/dev/null 2>&1 && return; sleep 0.2; done; echo "FAIL MariaDB doesn't start"; tail -20 my.log; exit 1; }
up
q() { mariadb -S /run/mysqld/s -N -e "$1"; }
q "create database a; create table a.t(id bigint auto_increment primary key, v varchar(200), k int, key(k)) engine=innodb"
for n in 1 16; do
	w=$(written)
	t=$(mariadb-slap -S /run/mysqld/s --create-schema=a --no-drop --concurrency=$n --number-of-queries=$((n == 1 ? 1500 : 12000)) \
		--query="insert into a.t(v,k) values(repeat('x',150), rand()*1000000)" --csv | cut -d, -f3)
	echo "MariaDB, $n clients: $(python3 -c "print(round($([ $n = 1 ] && echo 1500 || echo 12000)/$t))") a second, $(($(written) - w)) MB"
done
q "create table a.k(id int primary key) engine=innodb"
( i=0; while i=$((i + 1)); do q "insert into a.k values($i)" 2>/dev/null || break; echo $i; done >my.out ) & p=$!
sleep 3; kill -9 $my; wait $p $my 2>/dev/null || true
up
last=$(tail -1 my.out)
is "MariaDB killed: all $last there" "$(q "select count(*)>=$last from a.k")" 1
is "MariaDB killed: sound" "$(q "check table a.t extended; check table a.k extended" | grep -c "OK$")" 2
mariadb-admin -S /run/mysqld/s shutdown; wait $my || true
[ $fails = 0 ]
