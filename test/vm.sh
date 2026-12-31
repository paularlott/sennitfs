#!/bin/sh
# Runs virtual machines with their disks on the mount: three machines with a master
# and a chunk server each, and two mounts, all in one container, each machine an
# address. qemu, the mount, the active master and a chunk server are killed while a
# guest writes, all are restarted one after another, snapshots, clones and live
# migration are tried, and after each the guest has to be sound and to have all that
# it had synced. Needs /dev/kvm.
#   test/vm.sh [STEP...]    boot trim locks killed failover restart snapshot clone migrate, or all of these
#                           fio measures in the guest, raw and qcow2, on SennitFS and on the container's disk
#                           fuse measures what the way through the kernel takes
# SENNIT is a binary to use instead of building one, DELAY the delay of each packet
# (0.1ms), SECS how long each measurement takes (10), RUNS how often each is made (2).
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-vm-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	if [ -n "${SENNIT:-}" ]; then cp "$SENNIT" "$tmp/sennit"; else
		CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -trimpath -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/vm.sh test/vm.py test/vm-guest.py "$tmp/"; chmod 755 "$tmp" "$tmp"/*
	timeout "${LIMIT:-1500}" docker run --rm --privileged --device /dev/kvm --cpus 6 --memory 10g --name $name -v "$tmp:/t:ro" -v /data \
		-e DELAY="${DELAY:-0.1ms}" -e SECS="${SECS:-10}" -e RUNS="${RUNS:-2}" alpine:latest sh /t/vm.sh inside "$@"
	exit
fi
shift
command -v qemu-img >/dev/null || apk add -q python3 coreutils procps iproute2 iproute2-tc fio e2fsprogs util-linux-misc qemu-img qemu-system-$(uname -m) linux-virt >/dev/null
for i in 1 2 3; do ip addr add 10.9.0.$i/32 dev lo 2>/dev/null || true; done
tc qdisc replace dev lo root netem delay "$DELAY" limit 100000
exec python3 /t/vm.py "$@"
