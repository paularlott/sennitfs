#!/bin/sh
# Counts what the chunk stores, or a master's metadata, write to a disk: an ext4 filesystem of 512 GB of
# its own (the file behind it takes only what is used), in a container.
#   test/wear.sh chunks|meta [flags of cmd/chunkbench or cmd/metabench]
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-wear-$$
	trap 'docker rm -f $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/" ./cmd/chunkbench ./cmd/metabench
	cp test/wear.sh "$tmp/"
	docker run --rm --privileged --name $name -v "$tmp:/t:ro" alpine:latest sh /t/wear.sh inside "$@"
	exit
fi
shift
apk add -q e2fsprogs losetup mount
truncate -s 512G /disk.img
mkfs.ext4 -q /disk.img
dev=$(losetup -f --show /disk.img)
trap 'cd /; umount /d; losetup -d $dev' EXIT
mkdir /d; mount -t ext4 -o noatime,noinit_itable $dev /d
echo "ext4, 512 GB, $(df -i /d | awk 'END {print $2}') inodes"
what=$1; shift
case $what in
chunks) /t/chunkbench --dir /d --device /sys/block/${dev##*/} --only wear "$@" ;;
meta) /t/metabench --dir /d --device /sys/block/${dev##*/} "$@" ;;
esac
