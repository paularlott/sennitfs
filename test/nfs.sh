#!/bin/sh
# Runs a whole cluster in a privileged container of its own, mounts both of its
# NFS servers with Linux's client, and uses the same files over NFS and S3, also
# while the active master is paused or a chunk server is.
#   test/nfs.sh [3|4]      NFS version, 4 by default
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-e2e-$$
	trap 'docker rm -f $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/nfs.sh test/s3.sh "$tmp/"
	timeout 280 docker run --rm --privileged --memory 4g --name $name -v "$tmp:/t:ro" alpine:latest sh /t/nfs.sh inside "${1:-4}"
	exit
fi

v=$2; fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q nfs-utils rclone coreutils procps
cd /root
/t/sennit dev --dir /root/dev >/root/dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
export SENNIT_CONFIG=/root/dev/m1.toml
. /root/dev/s3-user
export RCLONE_CONFIG=/dev/null RCLONE_CONFIG_S_TYPE=s3 RCLONE_CONFIG_S_PROVIDER=Other RCLONE_CONFIG_S_ENDPOINT=http://127.0.0.1:7790 \
	RCLONE_CONFIG_S_ACCESS_KEY_ID=$AWS_ACCESS_KEY_ID RCLONE_CONFIG_S_SECRET_ACCESS_KEY=$AWS_SECRET_ACCESS_KEY
for p in 7795 7796; do
	if [ $v = 3 ]; then o=vers=3,nolock,mountport=$p,mountproto=tcp; else o=vers=4.0; fi
	mkdir -p /mnt/$p; timeout 20 mount -t nfs -o $o,proto=tcp,port=$p,nosharecache,hard,actimeo=1 127.0.0.1:/demo /mnt/$p
done
a=/mnt/7795; b=/mnt/7796
sum() { md5sum | cut -d' ' -f1; }

mkdir $a/dir; head -c 20000000 /dev/urandom >/tmp/x; cp /tmp/x $a/dir/x; chown 12:34 $a/dir/x; chmod 640 $a/dir/x
is "written over NFS, read over S3" "$(rclone cat S:demo/dir/x | sum)" "$(sum </tmp/x)"
head -c 30000000 /dev/urandom >/tmp/y; rclone copyto /tmp/y S:demo/dir/y --s3-upload-cutoff 5M --s3-chunk-size 5M; sleep 1.2
is "written over S3 in parts, read over NFS" "$(sum <$b/dir/y)" "$(sum </tmp/y)"
rclone copyto /tmp/y S:demo/dir/x; sleep 1.2
is "replaced over S3, a file keeps its owner and mode" "$(stat -c '%u %g %a' $b/dir/x) $(sum <$b/dir/x)" "12 34 640 $(sum </tmp/y)"
echo patched | dd of=$b/dir/y bs=1 seek=12345678 conv=notrunc status=none; echo patched | dd of=/tmp/y bs=1 seek=12345678 conv=notrunc status=none
is "a few bytes changed over NFS" "$(rclone cat S:demo/dir/y | sum) $(sum <$a/dir/y)" "$(sum </tmp/y) $(sum </tmp/y)"
mv $a/dir/y $a/moved; sleep 1.2
is "renamed" "$(ls $b/dir) $(rclone lsf S:demo --files-only)" "x moved"

# Faults while both servers are written to. The mounts are hard: nothing may fail.
copy() { # name, runs until stopped; keeps sums of what was saved with fsync
	n=0
	while [ ! -e /tmp/stop ]; do
		head -c $((n % 7 * 300000 + 1000)) /dev/urandom >/tmp/w$1
		dd if=/tmp/w$1 of=$2/f$1-$n bs=256k conv=fsync status=none || { echo "write $1-$n failed" >>/tmp/failed; }
		echo "$(sum </tmp/w$1)  f$1-$n" >>/tmp/sums; n=$((n + 1))
	done
}
: >/tmp/failed; copy 1 $a & w1=$!; copy 2 $b & w2=$!
sleep 3
active=$(/t/sennit status | awk '$3 == "active" {print $1; exit}')
pid=$(pgrep -f "run --config /root/dev/$active.toml"); echo "pausing $active"; kill -STOP $pid; sleep 15
next=$(SENNIT_CONFIG=/root/dev/admin.toml /t/sennit status | awk '$3 == "active" {print $1; exit}')
[ -n "$next" ] && [ "$next" != "$active" ] && echo "ok $next took over" || { echo "FAIL no other master took over: '$next'"; fails=1; }
kill -CONT $pid; sleep 3
pid=$(pgrep -f "run --config /root/dev/c2.toml"); echo "pausing c2"; kill -STOP $pid; sleep 10; kill -CONT $pid; sleep 2
touch /tmp/stop; wait $w1 $w2
is "no write failed" "$(cat /tmp/failed)" ""
echo "note $(wc -l </tmp/sums) files written and saved meanwhile"
sleep 1.2
is "all of them are right on the other server" "$(cd $b && grep ' f1-' /tmp/sums | md5sum -c --quiet 2>&1)$(cd $a && grep ' f2-' /tmp/sums | md5sum -c --quiet 2>&1)" ""
rclone copy S:demo /tmp/all --include 'f*'
is "and over S3" "$(cd /tmp/all && md5sum -c --quiet /tmp/sums 2>&1)" ""
cd /; umount $a; umount $b
sh /t/s3.sh /root/dev/s3-user http://127.0.0.1:7790 http://127.0.0.1:7791 || fails=1
grep -h "level=ERROR\|panic" /root/dev/*.log | head -5
kill -INT $dev; wait $dev || true
[ $fails = 0 ] && echo "PASSED NFSv$v" || { echo FAILED; exit 1; }
