#!/bin/sh
# One of two masters is lost while files and a database are written, and the other
# goes on alone with "sennit master promote": each synced file has to be there, and
# what runs has to go on. In a container of its own.
#   test/promote.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-promote-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/promote.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 280 docker run --rm --privileged --cpus 4 --memory 4g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/promote.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
has() { case "$2" in *"$3"*) echo "ok $1";; *) echo "FAIL $1: '$3' isn't in '$2'"; fails=1;; esac; }
apk add -q python3 coreutils findutils procps
cd /data
/t/sennit key cluster >key; chmod 600 key
# Two machines with a master and disks each, and one that only has disks.
for i in 1 2 3; do
	mkdir -p n$i/disk
	cat >n$i.toml <<-T
	name = "n$i"
	cluster_key_file = "key"
	masters = ["n1=127.0.0.1:7100", "n2=127.0.0.1:7200"]
	data = "n$i"
	listen = "127.0.0.1:7${i}00"
	[chunks]
	disks = ["n$i/disk"]
	T
	[ $i = 3 ] || echo "[master]" >>n$i.toml
done
run() { /t/sennit run --config n$1.toml >>n$1.log 2>&1 & }
stop() { pkill ${2:-} -f "config n$1.toml" || true; while pgrep -f "config n$1.toml" >/dev/null; do sleep 0.05; done; }
s() { /t/sennit "$@" --config n2.toml; }
ready() { # active masters, servers up
	for i in $(seq 120); do s status >st 2>/dev/null && grep -q " active " st && [ "$(grep -c " up " st)" = $1 ] && return; sleep 0.5; done
	echo "FAIL not ready"; cat st; tail -5 n?.log; exit 1
}
run 1; run 2; run 3; ready 3
# So that it is the active one that is lost.
for i in $(seq 10); do grep -q "^n1 .* active " st && break; stop 2; ready 2; run 2; ready 3; sleep 1; done
has "n1 is active" "$(grep "^n1 " st)" active
s bucket create files --copies 2
mkdir -p /m; /t/sennit mount --config n3.toml /m 2>>mount.log &
for i in $(seq 100); do grep -q " /m fuse" /proc/mounts && break; sleep 0.1; done

# Each name is only printed once the file is synced, or the row.
cat >files.py <<'P'
import os, sys, time
d = sys.argv[1]; os.makedirs(d, exist_ok=True); n = 0
while True:
    n += 1
    with open(f"{d}/{n}", "w") as h: h.write(f"content {n}"); h.flush(); os.fsync(h.fileno())
    print(n, flush=True)
P
cat >lite.py <<'P'
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], isolation_level=None, timeout=60)
c.execute("pragma journal_mode=wal"); c.execute("pragma synchronous=full"); c.execute("create table t(id integer primary key, v text)")
n = 0
while True:
    n += 1; c.execute("insert into t values(?, ?)", (n, "x" * 200)); print(n, flush=True)
P
python3 files.py /m/files/a >files.out 2>files.err & 
python3 lite.py /m/files/a.db >lite.out 2>lite.err &
sleep 5; is "the database has a journal" "$([ "$(find n? -path '*/journals/*' -name boot | wc -l)" -ge 1 ] && echo yes)" yes

if /t/sennit master promote --config n2.toml --yes >out 2>&1; then echo "FAIL promoted while it runs"; fails=1; else has "not while it runs" "$(cat out)" "Stop SennitFS on this machine first"; fi
stop 1 -9
sleep 3; was=$(tail -1 files.out); sleep 2; is "nothing is written with one of two" "$(tail -1 files.out)" "$was"
row=$(tail -1 lite.out); echo "note $was files and $row rows were synced"
stop 2
# It has to look whether the other is really gone.
run 1; for i in $(seq 50); do grep -c "SennitFS is running" n1.log | grep -q 2 && break; sleep 0.1; done; sleep 1
if /t/sennit master promote --config n2.toml --yes >out 2>&1; then echo "FAIL promoted beside the other"; fails=1; else has "nor beside the other" "$(cat out)" "is running"; fi
stop 1 -9
if echo n | /t/sennit master promote --config n2.toml >out 2>&1; then echo "FAIL no isn't taken for an answer"; fails=1; fi
has "it says what it has" "$(cat out)" "It has every confirmed change."
is "nothing was changed" "$(ls n2 | grep -c promote)" 0
/t/sennit master promote --config n2.toml --yes >out 2>&1 || { echo "FAIL promote"; cat out; exit 1; }
sed 's/^/note /' out
begun=$(date +%s); run 2; ready 2; echo "note well $(($(date +%s) - begun)) s after the start"
is "it is the only master" "$(s master list | cut -d= -f1)" n2

# What ran all the time goes on.
for i in $(seq 60); do [ "$(tail -1 files.out)" -gt $((was + 20)) ] && break; sleep 0.5; done
[ "$(tail -1 files.out)" -gt "$was" ] && echo "ok a program on the mount goes on writing" || { echo "FAIL it stopped: $(cat files.err)"; fails=1; }
[ "$(tail -1 lite.out)" -gt "$row" ] && echo "ok the database goes on" || { echo "FAIL the database stopped: $(tail -2 lite.err)"; fails=1; }
pkill -f files.py || true; pkill -f lite.py || true; sleep 1
check() { # mount: what was synced and isn't there
	python3 - $1 <<-'P'
	import sqlite3, sys
	d = sys.argv[1]; n = int(open("files.out").read().split()[-1]); bad = []
	for i in range(1, n + 1):
	    try:
	        if open(f"{d}/files/a/{i}").read() != f"content {i}": bad.append(i)
	    except OSError as e: bad.append((i, str(e)))
	c = sqlite3.connect(f"{d}/files/a.db", timeout=60); m = int(open("lite.out").read().split()[-1])
	print("files missing", bad[:5], "rows missing", m - c.execute("select count(*) from t where id <= ?", (m,)).fetchone()[0], c.execute("pragma integrity_check").fetchone()[0])
	P
}
is "all that was synced is there" "$(check /m 2>&1)" "files missing [] rows missing 0 ok"
mkdir -p /b; /t/sennit mount --config n3.toml /b 2>>mount.log &
for i in $(seq 100); do grep -q " /b fuse" /proc/mounts && break; sleep 0.1; done
is "and for another mount" "$(check /b 2>&1)" "files missing [] rows missing 0 ok"

# The lost one comes back as it was.
run 1; ready 3
for i in $(seq 100); do grep -q "no longer takes part" n1.log && break; sleep 0.2; done
has "its master doesn't take part" "$(grep "no longer takes part" n1.log | tail -1)" "only one"
echo more >/m/files/more; sync /m; is "the other goes on" "$(cat /b/files/more)" more
stop 1; mv n1/master n1/old; mv n1.log n4.log; run 1
for i in $(seq 100); do grep -q "SennitFS is running" n1.log && break; sleep 0.1; done; ready 3
s master add n1=127.0.0.1:7100; for i in $(seq 100); do s status >st; grep "^n1 " st | grep -q following && break; sleep 0.3; done
has "without its data it can be added" "$(grep "^n1 " st)" following
for i in $(seq 90); do [ "$(s status --check >/dev/null 2>&1; echo $?)" -lt 2 ] && break; sleep 1; done
has "no file is damaged" "$(s repair damaged 2>&1)" "0 files can't be read"
is "  and all is still there" "$(check /b 2>&1)" "files missing [] rows missing 0 ok"
grep -h "level=ERROR\|panic" n?.log | grep -v "no longer takes part" | head -5
exit $fails
