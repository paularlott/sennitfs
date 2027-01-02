#!/bin/sh
# The same random things, many a second, in SennitFS and on an ordinary disk, by several
# programs at once: what a program sees has to be the same. In a container.
#   test/same.sh [SECONDS] [PROGRAMS] [FIRST SEED]
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-same-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT; trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/same.sh test/same.py test/ctime.py "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	docker run --rm --privileged --memory 6g --cpus 6 --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/same.sh inside "${1:-60}" "${2:-8}" "${3:-$(date +%s)}"
	exit
fi
apk add -q python3 coreutils e2fsprogs >/dev/null; cd /data
truncate -s 3G disk.img; mkfs.ext4 -q disk.img; mkdir /disk
for i in 1 2 3 4 5; do mount -o loop disk.img /disk 2>/dev/null && break; sleep 1; done; mountpoint -q /disk # another may take the loop device
/t/sennit dev --dir /data/dev >out 2>&1 &
for i in $(seq 100); do grep -q "is running" out && break; sleep 0.3; done
for i in $(seq 60); do cat dev/*.log 2>/dev/null | grep -q "have this version now" && break; sleep 0.3; done # as times of folders are kept since then
for m in a b; do
	mkdir /$m; /t/sennit mount --config /data/dev/mount.toml --path demo /$m 2>m$m.log &
	for i in $(seq 100); do grep -q " /$m fuse" /proc/mounts && break; sleep 0.1; done
done
bad=0 pids=
python3 /t/ctime.py /a /b || bad=1
for n in $(seq "$3"); do
	s=$(($4 + n)); python3 /t/same.py $s "$2" /disk/$s /a/$s /b/$s >$s.out 2>&1 & pids="$pids $!"
done
for p in $pids; do wait $p || bad=1; done
cat [0-9]*.out
grep -hE "level=ERROR|panic" m?.log out | head -5 || true
[ $bad = 0 ] && echo PASSED || echo FAILED
exit $bad
