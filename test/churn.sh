#!/bin/sh
# What small changes in a large file make chunk servers and masters write to their
# disks, clearing up included. Three machines in one container, two copies.
#   test/churn.sh CHUNK LOAD [MB]     CHUNK like 1MiB; LOAD: even, hot or sqlite; MB: of the file, 1024
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-churn-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/churn.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 290 docker run --rm --privileged --cpus 2 --memory 3g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/churn.sh inside "$@"
	exit
fi
chunk=$2 load=$3 mb=${4:-1024}
apk add -q python3 coreutils procps iproute2 iproute2-tc fio >/dev/null
tc qdisc add dev lo root netem delay 0.1ms limit 100000 2>/dev/null || echo 'no delay on the network'
cd /data; /t/sennit key cluster >key
ms='"n1=10.9.0.1:7000", "n2=10.9.0.2:7000", "n3=10.9.0.3:7000"'
for i in 1 2 3; do
	ip addr add 10.9.0.$i/32 dev lo; mkdir -p n$i/disk
	cat >n$i.toml <<-T
	name = "n$i"
	cluster_key_file = "key"
	masters = [$ms]
	data = "n$i"
	listen = "10.9.0.$i:7000"
	[master]
	unused_time = "5s"
	delete_wait = "5s"
	scan_every = "5s"
	[chunks]
	disks = ["n$i/disk"]
	T
	/t/sennit run --config n$i.toml >n$i.log 2>&1 & echo $! >>pids
done
for i in $(seq 60); do /t/sennit bucket create --chunk-size $chunk vms --config n1.toml >/dev/null 2>&1 && break; sleep 0.5; done
up() { /t/sennit mount --config n1.toml /a >>mount.log 2>&1 & m=$!; for i in $(seq 100); do grep -q " /a fuse" /proc/mounts && break; sleep 0.1; done; }
again() { kill $m; wait $m 2>/dev/null || true; echo 3 >/proc/sys/vm/drop_caches; up; } # nothing cached
mkdir /a; up
wrote() { t=0; for p in $(cat pids); do t=$((t + $(awk '/^write_bytes/ {print $2}' /proc/$p/io))); done; echo $t; }
settle() { was=0; for i in $(seq 25); do sleep 3; now=$(wrote); [ $((now - was)) -lt 300000 ] && [ $i -gt 8 ] && break; was=$now; done; sync; }
if [ $load != sqlite ]; then fio --name=fill --filename=/a/vms/disk --size=${mb}m --bs=1m --rw=write --end_fsync=1 --refill_buffers >/dev/null; settle; fi
a=$(wrote)
case $load in
even) dist= ;; hot) dist=--random_distribution=zipf:1.1 ;; esac
if [ $load = sqlite ]; then
	n=$(python3 - <<'P'
import sqlite3, time, os
c = sqlite3.connect("/a/vms/db", isolation_level=None); c.execute("pragma journal_mode=wal"); c.execute("create table t(k integer primary key, v)")
n, t = 0, time.time()
while time.time() - t < 60:
    c.execute("insert into t values(?,?)", (int.from_bytes(os.urandom(6), "big"), os.urandom(200))); n += 1; time.sleep(.003)
print(n)
P
)
else
	fio --name=x --filename=/a/vms/disk --size=${mb}m --bs=4k --rw=randwrite $dist --direct=1 --ioengine=libaio --iodepth=4 --fsync=32 --rate_iops=300 --runtime=60 --time_based --randseed=7 --norandommap --refill_buffers --minimal >out
	n=$(cut -d';' -f42,49 out | tr ';' ' ' | awk '{print $1}'); n=$((300 * 60))
fi
b=$(wrote); settle; c=$(wrote)
echo "$chunk $load: $n changes, $(((b - a) / n / 102))/10 KB a change while it ran, $(((c - a) / n / 102))/10 KB with what came after, $(((c - a) / 1000000)) MB in all"
[ $load = sqlite ] && exit
rnd() { fio --name=r --filename=/a/vms/disk --size=${mb}m --bs=4k --rw=randread --direct=1 --ioengine=libaio --iodepth=$1 --runtime=8 --time_based --minimal | cut -d';' -f8; }
again; t=$(date +%s%N); dd if=/a/vms/disk of=/dev/null bs=1M 2>/dev/null; t=$((($(date +%s%N) - t) / 1000000))
again; one=$(rnd 1); again; many=$(rnd 16)
echo "$chunk $load: read from start to end at $((mb * 1000 / t)) MiB/s, 4 KB here and there $one a second one at a time, $many with 16"
