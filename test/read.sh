#!/bin/sh
# Times reading through a mount with nothing cached: 4 KB here and there, a large
# file, and many small ones. Three machines with a master and a chunk server
# each, and perhaps a fourth, as network namespaces in one container, with a
# delay and a limit on what each sends.
#   test/read.sh
# SENNIT is a binary to use instead of building one, DELAY what a round trip
# takes (0.2ms), RATE the network's speed (2500mbit), AT=4 has the mount on a
# machine of its own and not on the first (1), SIZE is the large file's in MB
# (2000), FILES how many small ones (20000), ONLY some of "random large small",
# TIMES=1 shows where the mount spends it, PLAIN=1 has the small reads in data
# that can be compressed, MORE has flags for the mount.
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-read-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	if [ -n "${SENNIT:-}" ]; then cp "$SENNIT" "$tmp/sennit"; else
		CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/read.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 280 docker run --rm --privileged --cpus 8 --memory 8g --name $name -v "$tmp:/t:ro" -v /data \
		-e DELAY="${DELAY:-0.2ms}" -e RATE="${RATE:-2500mbit}" -e AT="${AT:-1}" -e SIZE="${SIZE:-2000}" -e FILES="${FILES:-20000}" \
		-e ONLY="${ONLY:-random large small}" -e TIMES="${TIMES:-}" -e PLAIN="${PLAIN:-}" -e MORE="${MORE:-}" alpine:latest sh /t/read.sh inside
	exit
fi
apk add -q coreutils iproute2 iproute2-tc python3 procps fio
cd /data
half=$(python3 -c "print(float('$DELAY'.rstrip('ms')) / 2)")ms
ip link add name net0 type bridge; ip link set net0 up
for m in 1 2 3 4; do
	ip netns add n$m; ip -n n$m link set lo up
	ip link add p$m type veth peer name e0 netns n$m
	ip link set p$m master net0 up
	ip -n n$m addr add 10.9.0.$m/24 dev e0; ip -n n$m link set e0 up
	ip netns exec n$m tc qdisc add dev e0 root netem delay $half rate $RATE limit 100000
	tc qdisc add dev p$m root netem rate $RATE limit 100000 # and on what it gets
done
/t/sennit key cluster >key; chmod 600 key
for m in 1 2 3; do
	cat >n$m.toml <<T
name = "n$m"
cluster_key_file = "/data/key"
masters = ["n1=10.9.0.1:7700", "n2=10.9.0.2:7700", "n3=10.9.0.3:7700"]
data = "/data/n$m"
listen = "10.9.0.$m:7700"
[master]
[chunks]
disks = ["/data/n$m/disk"]
T
	mkdir -p n$m/disk
	ip netns exec n$m /t/sennit run --config n$m.toml >>n$m.log 2>&1 &
done
s() { ip netns exec n1 /t/sennit "$@" --config /data/n1.toml; }
for i in $(seq 100); do [ "$(s status 2>/dev/null | grep -c " up ")" -ge 3 ] && break; sleep 0.3; done
s bucket create --copies 2 one >/dev/null; s bucket create --copies 2 --chunk-size 64KiB small >/dev/null
up() {
	mkdir -p /m; SENNIT_TIMES=/data/times nsenter --net=/run/netns/n$AT /t/sennit mount --config n1.toml $MORE /m 2>>mount.log & 
	for i in $(seq 100); do grep -q " /m fuse" /proc/mounts && break; sleep 0.1; done
	mnt=$(pgrep -f "sennit mount" | tail -1)
}
cold() { sync -f /m; umount /m; while pgrep -f "sennit mount" >/dev/null; do sleep 0.1; done; sync; up; ls /m >/dev/null; echo 3 >/proc/sys/vm/drop_caches; }
got() { ip netns exec n$AT cat /sys/class/net/e0/statistics/rx_bytes; }
begin() { [ -z "$TIMES" ] || { kill -USR1 $mnt; sleep 0.3; }; b=$(got); t=$(date +%s%N); }
took() { t=$(python3 -c "print(round(($(date +%s%N) - $t) / 1e9, 2))"); b=$(($(got) - b)); }
times() { [ -z "$TIMES" ] || { rm -f times; kill -USR1 $mnt; sleep 0.3; sed 's/^/    /' times; }; }
up
for o in $ONLY; do case $o in
random)
	for d in one small; do fio --name=x --directory=/m/$d --filename=f --size=256m --bs=1m --rw=write --end_fsync=1 ${PLAIN:+--buffer_compress_percentage=60 --buffer_compress_chunk=4k --refill_buffers} >/dev/null; done
	for d in one small; do
		cold; begin
		fio --name=x --directory=/m/$d --filename=f --size=256m --bs=4k --rw=randread --direct=1 --numjobs=4 --randrepeat=0 --time_based --runtime=5 --ioengine=psync --output-format=json --group_reporting >fio.json
		took
		python3 -c "
import json; r=json.load(open('fio.json'))['jobs'][0]['read']
print('random 4 KB reads, 4 at once, chunks of', {'one': '1 MiB:', 'small': '64 KiB:'}['$d'], round(r['iops']), 'a second,', round($b/r['total_ios']), 'bytes received for each, middle', round(r['clat_ns']['percentile']['50.000000']/1000), 'us, 99%', round(r['clat_ns']['percentile']['99.000000']/1000), 'us')"
		times
	done;;
large)
	head -c ${SIZE}000000 /dev/urandom >/data/big; want=$(md5sum </data/big); cp /data/big /m/one/big; rm /data/big
	cold; begin; dd if=/m/one/big of=/dev/null bs=1M 2>/dev/null; took
	echo "one file of $SIZE MB: $t s, $(python3 -c "print(round($SIZE/$t))") MB/s, $((b / 1000000)) MB received"; times
	[ "$(md5sum </m/one/big)" = "$want" ] || echo "FAIL: it isn't the same";;
small)
	cat >small.py <<'P'
import os, random, sys, multiprocessing
mp = multiprocessing.get_context("fork")
def make(a):
    r = random.Random(a)
    d = f"/m/one/s/{a // 100}/{a}"; os.makedirs(d, exist_ok=True)
    for k in range(int(sys.argv[2]) // 1000):
        with open(f"{d}/{k}", "wb") as f: f.write(r.randbytes(r.randint(300, 16000)))
def read(dirs):
    n = 0
    for d in dirs:
        for f in sorted(os.scandir(d), key=lambda e: e.name):
            with open(f.path, "rb") as f: n += len(f.read())
    return n
if sys.argv[1] == "make":
    with mp.Pool(8) as p: p.map(make, range(1000))
else:
    dirs = [d for d, _, l in os.walk("/m/one/s") if l]
    k = int(sys.argv[3])
    with mp.Pool(k) as p: print(sum(p.map(read, [dirs[i::k] for i in range(k)], 1)))
P
	python3 small.py make $FILES; all=""
	for k in 1 8; do
		cold; begin; n=$(python3 small.py read $FILES $k); took
		echo "$FILES small files, $k reading: $t s, $((b / 1000000)) MB received"; times
		[ "${all:-$n}" = $n ] || echo "FAIL: $n bytes, not $all"; all=$n
	done;;
esac; done
grep -hE "WARN|ERROR|panic" mount.log n?.log | grep -v "waiting for" | cut -c1-200 | sort | uniq -c | head -5 || true
