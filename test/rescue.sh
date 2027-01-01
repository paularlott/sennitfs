#!/bin/sh
# All masters are lost for good, and a real cluster in a container of its own
# starts again from a copy of the metadata: every file that was there when the
# copy was made has to be there, with all that belongs to it.
#   test/rescue.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-rescue-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/rescue.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 280 docker run --rm --privileged --cpus 4 --memory 6g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/rescue.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
has() { case "$2" in *"$3"*) echo "ok $1";; *) echo "FAIL $1: '$3' isn't in '$2'"; fails=1;; esac; }
apk add -q rclone python3 coreutils findutils procps
cd /data
/t/sennit dev --dir /data/dev --chunks 4 --disks 1 --s3 1 --nfs 0 >dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
kill $dev; wait $dev || true # it only made the configurations: it ends when one of them does
run() { /t/sennit run --config /data/dev/$1.toml >>/data/dev/$1.log 2>&1 & }
stop() { pkill -9 -f "/dev/$1.toml" || true; while pgrep -f "/dev/$1.toml" >/dev/null; do sleep 0.05; done; }
s() { /t/sennit "$@" --config /data/dev/m1.toml; }
ready() { # servers up
	for i in $(seq 120); do s status >st 2>/dev/null && grep -q " active " st && [ "$(grep -c " up " st)" = $1 ] && return; sleep 0.5; done
	echo "FAIL not ready"; cat st; tail -5 dev/m?.log; exit 1
}
for i in m1 m2 m3 c1 c2 c3 c4 s3-1; do run $i; done
ready 4
. dev/s3-user
export RCLONE_CONFIG=/dev/null RCLONE_CONFIG_S_TYPE=s3 RCLONE_CONFIG_S_PROVIDER=Other RCLONE_CONFIG_S_ENDPOINT=http://127.0.0.1:7790 \
	RCLONE_CONFIG_S_ACCESS_KEY_ID=$AWS_ACCESS_KEY_ID RCLONE_CONFIG_S_SECRET_ACCESS_KEY=$AWS_SECRET_ACCESS_KEY
mounted() { mkdir -p $1; /t/sennit mount --config dev/m1.toml $1 2>>mount.log & for i in $(seq 100); do grep -q " $1 fuse" /proc/mounts && return; sleep 0.1; done; echo "FAIL no mount"; exit 1; }
s bucket create --copies 3 three; s user create --s3 demo:ro --mount demo:ro bob >/dev/null
mounted /a

cat >make.py <<'P'
import os, sys, random
d, n = sys.argv[1], int(sys.argv[2])
for i in range(n):
    f = f"{d}/{i%20}/{i}"
    os.makedirs(os.path.dirname(f), exist_ok=True)
    with open(f, "wb") as h: h.write(os.urandom(random.choice([0, 10, 3000, 90000])))
    os.chown(f, 1000 + i % 7, 2000 + i % 5); os.chmod(f, [0o644, 0o600, 0o751, 0o4755][i % 4]); os.utime(f, ns=(0, 1700000000123456789 + i))
    if i % 50 == 0: os.symlink(f"{i}", f + ".link")
os.sync()
P
sums() { (cd $1 && find . ! -path "./*/since*" ! -type d -printf '%p %U %G %m %s %T@ %l\n' | sort; find . -type d ! -path "./*/since*" -printf '%p %U %G %m\n' | sort; find . -type f ! -path "./*/since*" -print0 | sort -z | xargs -0 md5sum); }
python3 make.py /a/demo/one 3000; python3 make.py /a/three/two 1000
head -c 30000000 /dev/urandom >big; rclone copyto big S:demo/s3/big --s3-upload-cutoff 5M --s3-chunk-size 5M; rclone copyto big S:demo/plain --header-upload "x-amz-meta-colour: blue"
sync /a; sleep 1.5; sums /a >before; wc -l <before | sed 's/^/note lines to compare: /'
buckets() { s bucket list | awk '{print $1, $2, $3, $4, $5}'; }; buckets >buckets; s user list >users

# An old disk, from before all that follows.
stop m3; cp -a dev/m3 old-m3; run m3; ready 4
# A database that is written all the time: its last changes are in a journal, which
# only the chunk servers have.
cat >lite.py <<'P'
import sqlite3, sys
c = sqlite3.connect(sys.argv[1], isolation_level=None)
c.execute("pragma journal_mode=wal"); c.execute("pragma synchronous=full"); c.execute("create table t(id integer primary key, v text)")
n = 0
while True:
    n += 1; c.execute("insert into t values(?, ?)", (n, "x" * 200)); print(n, flush=True)
P
python3 lite.py /a/demo/since.db >lite.out 2>/dev/null & lite=$!
sleep 3; is "the database has a journal" "$([ "$(find dev -path '*/journals/*' -name boot | wc -l)" -ge 1 ] && echo yes)" yes
out=$(s master backup copy --chunk-servers 2>&1); echo "note $out"; has "a copy in a file and on three machines" "$out" "copy, c"
is "nobody else can read it" "$(stat -c %a copy)" 600
is "three have it" "$(ls dev/c?/disk1/masters/*.copy | wc -l)" 3
for i in 1 2 3; do sleep 1.1; synced=$(tail -1 lite.out); s master backup copy --keep 2 --chunk-servers >/dev/null 2>&1; done
is "older ones are kept, as many as asked for" "$(ls copy* | tr '\n' ' ')$(ls dev/c?/disk1/masters/* | wc -l)" "copy copy.1 6"
if s master rescue copy --yes >out 2>&1; then echo "FAIL rescue over a master's data"; fails=1; else has "a master with data isn't rescued" "$(cat out)" "there is data of a master"; fi

sleep 1; kill -9 $lite; wait $lite 2>/dev/null || true

# What happens after the copy. A chunk server is away from here on.
stop c4
mkdir /a/demo/since; python3 make.py /a/demo/since/x 500
rm /a/demo/one/3/3 /a/demo/one/4/4; echo changed >/a/demo/one/5/5; dd if=/dev/urandom of=/a/demo/one/6/6 bs=100 count=1 conv=notrunc status=none; rclone copyto dev.out S:demo/plain; sync /a; sleep 1

for i in m1 m2 m3; do stop $i; rm -rf dev/$i; done
if s master rescue --chunk-servers 127.0.0.1:1 --yes >out 2>&1; then echo "FAIL rescue from nowhere"; fails=1; fi
if echo n | s master rescue copy >out 2>&1; then echo "FAIL no isn't taken for an answer"; fails=1; fi
is "nothing was changed" "$(ls dev/m1/master 2>/dev/null)" ""
servers=$(sed -n 's/^listen = "\(.*\)"/\1/p' dev/c1.toml dev/c2.toml dev/c3.toml | tr '\n' ',' | sed 's/,$//')
s master rescue --chunk-servers $servers --yes || { echo "FAIL rescue"; exit 1; }
begun=$(date +%s); run m1; run m2; run m3; ready 3; echo "note writes again $(($(date +%s) - begun)) s after the start"
has "it says that this is the only copy" "$(s status)" "there is only one master"
is "the others wait to be added" "$(s master list | cut -d= -f1)" m1
for i in m2 m3; do s master add $i=$(sed -n 's/^listen = "\(.*\)"/\1/p' dev/$i.toml); done
is "three masters again" "$(s master list | cut -d= -f1 | tr '\n' ' ')" "m1 m2 m3 "

mounted /b; sums /b >after
if cmp before after; then echo "ok every file is as it was at the copy, by content, owner, mode and time"; else diff before after | head; fails=1; fi
cp /b/demo/since.db* .; has "a database has all that was synced before the copy" "$(python3 -c "import sqlite3; c = sqlite3.connect('since.db'); print(c.execute('pragma integrity_check').fetchone()[0], c.execute('select count(*) >= $synced and count(*) = max(id), count(*), $synced from t').fetchone())" 2>&1)" "ok (1,"
is "what was made since is gone" "$(ls -d /b/demo/since 2>&1 | grep -c "No such")" 1
is "buckets" "$(buckets)" "$(cat buckets)"
is "S3 users" "$(s user list)" "$(cat users)"
is "read over S3, with the same secret" "$(rclone cat S:demo/s3/big | md5sum)" "$(md5sum <big)"
has "S3 metadata" "$(rclone lsjson --metadata S:demo/plain)" '"colour":"blue"'
umount /a; for i in $(seq 50); do pgrep -f "[m]ount --config dev/m1.toml /a" >/dev/null || break; sleep 0.1; done; mounted /a
sums /a >still; is "the other mount, once mounted again" "$(diff before still)" ""
python3 make.py /a/demo/new 500; python3 make.py /b/three/new 500; sync /a; sync /b; sleep 1.2
is "new files" "$(cd /a && find demo/new three/new -type f | sort | xargs md5sum | md5sum)" "$(cd /b && find demo/new three/new -type f | sort | xargs md5sum | md5sum)"
rclone copyto big S:demo/again; is "and over S3" "$(rclone cat S:demo/again | md5sum)" "$(md5sum <big)"

run c4; ready 4
for i in $(seq 60); do s repair damaged >list 2>note; grep -q "Not compared" note || break; sleep 1; done
is "no file is damaged, also with the chunk server that was away" "$(cat list)$(grep -c "Not compared" note)" 0
has "chunks from after the copy are kept" "$(cat note)" "aren't in that: "; sed 's/^/note /' note

# An old master's disk.
stop m3; mv dev/m3 new-m3; cp -a old-m3 dev/m3; run m3
for i in $(seq 100); do grep -q "no longer takes part" dev/m3.log && break; sleep 0.2; done
has "an old master is refused" "$(grep "no longer takes part" dev/m3.log | tail -1)" "rescued from a copy"
echo more >/a/demo/more; sync /a; is "and the others go on" "$(rclone cat S:demo/more)" more
stop m3; rm -rf dev/m3; run m3
for i in $(seq 100); do s status | awk '$1 == "m3"' | grep -q " following " && break; sleep 0.3; done
has "it joins once its disk is empty" "$(s status | awk '$1 == "m3"')" following
sleep 2; sums /b | grep -v "new\|again\|more" >x; grep -v "new\|again\|more" before | cmp - x && echo "ok all is still there" || fails=1
for m in m1 m2 m3; do stop $m; done
grep -h "level=ERROR\|panic" dev/*.log | grep -v "no longer takes part" | head -5
exit $fails
