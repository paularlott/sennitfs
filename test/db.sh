#!/bin/sh
# Databases on the mount: how many small synced changes a second there are with
# large and small chunks, and whether MariaDB and SQLite have all they said was
# saved after they are killed while writing. A whole cluster in a container.
#   test/db.sh [SENNIT]    another Linux binary, to compare
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-db-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	if [ -n "${1:-}" ]; then cp "$1" "$tmp/sennit"; else
		CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/db.sh test/db-one.sh test/apart.sh "$tmp/"
	timeout 280 docker run --rm --privileged --memory 8g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/db.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q fio python3 mariadb mariadb-client coreutils procps
cd /data
/t/sennit dev --dir /data/dev >dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
kill $dev; wait $dev || true
. /t/apart.sh
s() { /t/sennit "$@"; }
export SENNIT_CONFIG=/data/dev/m1.toml
buckets=demo
if s bucket create --config /data/dev/m1.toml --chunk-size 64KiB small >/dev/null 2>&1; then buckets="demo small"; fi
for b in $buckets; do
	mkdir -p /m/$b
	s mount --config /data/dev/m1.toml --path $b /m/$b 2>mount-$b.log &
	for i in $(seq 100); do grep -q " /m/$b fuse" /proc/mounts && break; sleep 0.1; done
	d=/m/$b/db
	echo "== $b"
	sh /t/db-one.sh $d || fails=1
	sum=$(md5sum <$d/w.db)
	sync; umount /m/$b
	s mount --config /data/dev/m1.toml --path $b /m/$b 2>>mount-$b.log &
	for i in $(seq 100); do grep -q " /m/$b fuse" /proc/mounts && break; sleep 0.1; done
	is "the same after mounting again" "$(md5sum <$d/w.db)" "$sum"
	umount /m/$b
	grep -i "warn\|error" mount-$b.log | head -5 || true
done
echo "== the container's own disk"; sh /t/db-one.sh /data/own || fails=1
pkill -f "sennit run" || true; wait || true
[ $fails = 0 ] && echo PASSED
