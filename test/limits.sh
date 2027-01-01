#!/bin/sh
# Quotas, permissions and snapshots on a real mount, and sending to another
# cluster, all in a privileged container of its own.
#   test/limits.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-limits-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/limits.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 280 docker run --rm --privileged --memory 6g --cpus 6 --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/limits.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
says() { w=$1 p=$2; shift 2; if out=$("$@" 2>&1); then echo "FAIL $w: it worked"; fails=1; elif echo "$out" | grep -qi -- "$p"; then echo "ok $w"; else echo "FAIL $w: $out"; fails=1; fi; }
apk add -q rclone coreutils procps sqlite su-exec
cd /data; s=/t/sennit
$s dev --dir /data/one >one.out 2>&1 &
$s dev --dir /data/two --port 17700 --masters 1 --chunks 2 --s3 0 --nfs=0 >two.out 2>&1 &
for c in one two; do for i in $(seq 100); do grep -q "is running" $c.out && break; sleep 0.3; done; grep -q "is running" $c.out || { cat $c.out; exit 1; }; done
export SENNIT_CONFIG=/data/one/m1.toml
mkdir -p /m
$s mount --config /data/one/mount.toml --path demo /m 2>>mount.log &
for i in $(seq 100); do grep -q " /m fuse" /proc/mounts && break; sleep 0.1; done
grep -q " /m fuse" /proc/mounts || { cat mount.log; exit 1; }

# ---- quota
$s bucket set demo --quota 50MB; sleep 2
dd if=/dev/urandom of=/m/a bs=1M count=30 2>/dev/null; sync /m/a
sleep 2
is "df shows the quota" "$(df -B1 --output=size /m | tail -1 | tr -d ' ')" 49999872
says "a file beyond it" "quota" dd if=/dev/urandom of=/m/b bs=1M count=40 conv=fsync
is "not beyond it by much" "$([ "$(du -sb --apparent-size /m | cut -f1)" -le 52000000 ] && echo yes)" yes
dd if=/dev/urandom of=/m/a bs=1M count=5 conv=notrunc,fsync 2>/dev/null && echo "ok a change in place" || { echo "FAIL a change in place"; fails=1; }
rm /m/a /m/b; sync; sleep 2
dd if=/dev/urandom of=/m/c bs=1M count=40 conv=fsync 2>/dev/null && echo "ok room again" || { echo "FAIL room again"; fails=1; }
rm /m/c; $s bucket set demo --quota none; sleep 2

# ---- permissions
user() { n=$1; shift; $s user create $n --s3 demo --mount demo "$@" >$n.txt; }
user anna --uid 1000 --gid 1000,50; user ben --uid 1001; user free
r() { n=$1; shift; RCLONE_CONFIG=/dev/null RCLONE_CONFIG_S_TYPE=s3 RCLONE_CONFIG_S_PROVIDER=Other RCLONE_CONFIG_S_ENDPOINT=http://127.0.0.1:7790 \
	RCLONE_CONFIG_S_ACCESS_KEY_ID=$(awk '/^access key/{print $3}' $n.txt) RCLONE_CONFIG_S_SECRET_ACCESS_KEY=$(awk '/^secret key/{print $3}' $n.txt) rclone --retries 1 --low-level-retries 1 "$@"; }
mkdir /m/home /m/team; chown 1000:1000 /m/home; chmod 700 /m/home; chown 0:50 /m/team; chmod 2770 /m/team
echo hers >file
is "bucket: anybody writes, for the folder's owner" "$(r free copyto file S:demo/home/free && stat -c %u:%g /m/home/free)" 1000:1000
is "bucket: anybody reads" "$(r ben cat S:demo/home/free)" hers
$s bucket set demo --permissions posix
says "posix: no uid" "AccessDenied\|denied" r free cat S:demo/home/free
says "posix: a folder of another" "AccessDenied\|denied" r ben cat S:demo/home/free
says "posix: and into it" "403" r ben copyto file S:demo/home/ben
is "posix: her own" "$(r anna cat S:demo/home/free)" hers
is "posix: by a second group, the folder gives its group" "$(r anna copyto file S:demo/team/new/f && stat -c '%u:%g' /m/team/new/f; stat -c '%u:%g %a' /m/team/new)" "1000:50
1000:50 2755"
is "posix: a listing leaves out the closed" "$(r ben lsf -R --files-only S:demo | grep -c home)" 0
is "the mount says the same" "$(su-exec 1000:1000 cat /m/home/free; su-exec 1001:1001 cat /m/home/free 2>&1 | grep -c denied)" "hers
1"
$s bucket set demo --permissions bucket
is "and back" "$(r ben cat S:demo/home/free)" hers

# ---- snapshots, of a database that is being written to
sqlite3 /m/db "pragma journal_mode=wal; create table t(n integer primary key, x)" >/dev/null
( n=0; while [ ! -e /data/stop ]; do n=$((n + 1)); echo "insert into t values($n, hex(randomblob(500)));"; [ $((n % 50)) != 0 ] || echo ".shell echo $n >/data/now && mv /data/now /data/done"; done | sqlite3 /m/db ) & w=$!
sleep 1
for i in 1 2 3 4 5; do before=$(cat /data/done); $s snapshot create demo s$i >/dev/null; echo $before >/data/before$i; sleep 0.5; done
touch /data/stop; wait $w
is "snapshots aren't listed" "$(ls -A /m | grep -c snapshots)" 0
is "but there" "$(ls /m/.snapshots | tr '\n' ' ')" "s1 s2 s3 s4 s5 "
says "can't be written" "read-only" touch /m/.snapshots/s1/x
says "nor deleted" "read-only" rm /m/.snapshots/s1/db
says "nor changed" "read-only" chmod 777 /m/.snapshots/s1/db
for i in 1 2 3 4 5; do
	rm -rf /data/back; mkdir /data/back; cp /m/.snapshots/s$i/db* /data/back/
	is "the database in s$i is sound" "$(sqlite3 /data/back/db 'pragma integrity_check')" ok
	is "  with all that was saved before" "$([ "$(sqlite3 /data/back/db 'select count(*) from t')" -ge "$(cat /data/before$i)" ] && echo yes)" yes
done
sum() { (cd $1 && find . -type f | sort | xargs md5sum | md5sum); }
was=$(sum /m/.snapshots/s1); rm -rf /m/home; echo x >>/m/team/new/f; is "a snapshot stays as it was" "$(sum /m/.snapshots/s1)" "$was"
is "a file from it" "$(cp -p /m/.snapshots/s1/home/free /m/again && cat /m/again)" hers

# ---- to another cluster
$s bucket create there --config /data/two/m1.toml
mkdir /m/many; for i in $(seq 300); do echo $i >/m/many/$i; done; ln -s 1 /m/many/link; chown 1000:50 /m/many/7; sync
to="--to-masters $(grep -A9 masters /data/two/m1.toml | grep -o '127.0.0.1:[0-9]*' | head -1 | sed 's/^/m1=/') --to-key-file /data/two/admin.key"
$s send $to demo: there:copy; echo "ok sent"
echo changed >/m/many/9; rm /m/many/10; mv /m/many/11 /m/many/eleven; sync
is "what changed is sent" "$($s send $to demo: there:copy | grep -c 'what changed')" 1
mkdir /n; $s mount --config /data/two/mount.toml --path there/copy /n 2>>mount.log &
for i in $(seq 100); do grep -q " /n fuse" /proc/mounts && break; sleep 0.1; done
look() { (cd $1 && find . -exec stat -c '%n %F %u:%g %a %s' {} + | grep -v 'directory' | sort | md5sum); }
is "the same files, owners and modes" "$(look /n)" "$(look /m)"
is "and content" "$(sum /n)" "$(sum /m)"
umount /m /n
grep -E "ERROR|panic" mount.log one.out two.out | head -5
[ $fails = 0 ] && echo "all passed"
exit $fails
