#!/bin/sh
# Buckets whose writes wait for some of the copies only, with a real cluster of
# 3 chunk servers in a container of its own: the others come right after, also
# when a chunk server was down or the active master was killed meanwhile. The
# mount and one chunk server are on a machine of their own, as far as the network
# goes.
#   test/copies.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-copies-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/copies.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 280 docker run --rm --privileged --memory 6g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/copies.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q python3 coreutils procps iproute2
cd /data
/t/sennit dev --dir /data/dev --chunks 3 --disks 1 --s3 0 --nfs 0 >dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
ip netns add cl; ip link add v0 type veth peer name v1 netns cl
ip addr add 10.9.0.1/24 dev v0; ip link set v0 up
for x in "addr add 10.9.0.2/24 dev v1" "link set v1 up" "link set lo up"; do ip -n cl $x; done
kill $dev; wait $dev || true # it only made the configurations: it ends when one of them does
# The keys went with the data of the masters. The cluster key works for all.
sed -i 's|^key_file = .*|cluster_key_file = "/data/dev/cluster.key"|' dev/c?.toml
rm -rf dev/m?/ dev/c?/; sed -i 's/127.0.0.1/10.9.0.1/g' dev/*.toml; sed -i '/^listen/s/10.9.0.1/10.9.0.2/' dev/c1.toml
run() { $2 /t/sennit run --config /data/dev/$1.toml >>/data/dev/$1.log 2>&1 & }
for i in m1 m2 m3 c2 c3; do run $i ""; done; run c1 "ip netns exec cl"
# Asks all masters, as one of them is killed.
s() { /t/sennit "$@" --config /data/dev/m1.toml; }
for i in $(seq 60); do s status 2>/dev/null | grep -q " active " && [ "$(s status | grep -c " up ")" = 3 ] && break; sleep 0.5; done
s bucket create --copies 3 b32; s bucket create --copies 3 --write-copies 3 b33; s bucket create b22
mkdir /a; nsenter --net=/run/netns/cl /t/sennit mount --config /data/dev/m1.toml --sync /a 2>/data/mount.log &
for i in $(seq 100); do grep -q " /a fuse" /proc/mounts && break; sleep 0.1; done

cat >make.py <<'P'
import os, sys, time
d, n, size = sys.argv[1], int(sys.argv[2]), int(sys.argv[3])
t = time.time()
for i in range(n):
    if i % 100 == 0: os.makedirs(f"{d}/{i//100}")
    with open(f"{d}/{i//100}/{i}", "wb") as f: f.write(os.urandom(size))
os.sync()
print("%.1f" % (time.time() - t))
P
# What the disks have, once it is as it should be: 1 when all three have $1.
stored() { s status | awk '/disk1/ {print $NF}' | sort -u | tr '\n' ' '; }
settled() { # chunks on each, seconds to wait
	for i in $(seq $(($2 * 5))); do [ "$(stored)" = "$1 " ] && { echo "$1 after $((i / 5)) s"; return; }; sleep 0.2; done
	echo "not: $(stored)"; s status >&2; tail -5 /data/dev/m?.log >&2
}
word() { echo "${1%% *}"; }

echo "note 3 copies, 2 at once: 4,000 small files in $(python3 make.py /a/b32/one 4000 3000) s"
r=$(settled 4000 20); echo "note $r"; is "every server gets each" "$(word "$r")" 4000
echo "note 3 copies, all at once: $(python3 make.py /a/b33/one 4000 3000) s"
r=$(settled 8000 5); is "every server gets each of those" "$(word "$r")" 8000
is "without the master" "$(s status | sed -n 's/.*(\([0-9]*\) copies made.*/\1/p')" 4000
sent() { ip netns exec cl cat /sys/class/net/v1/statistics/tx_bytes; }
before=$(sent)
echo "note 3 copies, 2 at once, 200 MB in files of 10 MB: $(python3 make.py /a/b32/big 20 10000000) s"
r=$(settled 8200 20); echo "note $r"; is "of large ones as well" "$(word "$r")" 8200
# It sends large chunks once, and who gets one passes it on. So it is as much as
# the content, or less by what is kept there, and more if others fetched from it.
out=$((($(sent) - before) / 1000000)); echo "note the writer's machine sent $out MB of 200"
is "the other copies aren't fetched from the machine that writes" "$((out > 120 && out < 240))" 1
is "nobody is told of too few" "$(s status | awk '/^too few copies/ {print $NF}')" 0

# With a chunk server down.
pkill -9 -f c3.toml
timeout 40 python3 make.py /a/b32/two 500 3000 >/data/took && r=0 || r=$?; is "writes go on with a chunk server down" "$r" 0
echo "note it took $(cat took) s"
timeout 6 python3 make.py /a/b33/two 1 3000 >/dev/null 2>&1 && r=done || r=waits
is "but not where all have to be there" "$r" waits
run c3 ""
r=$(settled 8701 60); echo "note $r"; is "it gets what it missed once it is back" "$(word "$r")" 8701

# The active master is killed with copies still to be made.
python3 make.py /a/b32/three 6000 3000 >/data/took3 & w=$!
sleep 1; a=$(s status | awk '$3 == "active" {print $1}'); pkill -9 -f "$a.toml"
wait $w && r=0 || r=$?; is "writes go on when the active master is killed" "$r" 0
for i in m1 m2 m3; do [ $i = $a ] || other=$i; done
s() { /t/sennit "$@" --config /data/dev/$other.toml; }
r=$(settled 14701 90); echo "note killed $a; $r"; is "the next one has the rest made" "$(word "$r")" 14701
is "none is lost, too many or too few" "$(s status | awk '/too few|too many|no copy/ {print $NF}' | tr '\n' ' ')" "0 0 0 "
exit $fails
