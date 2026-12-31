#!/bin/sh
# Three machines on two networks, and a fourth with a mount that is only on the
# first. Copies the chunk servers make from each other go over the second, and
# over the first while that is down. In a container, about a minute.
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-network-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT; trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/network.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	docker run --rm --privileged --memory 4g --cpus 6 --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/network.sh inside
	exit
fi
apk add -q coreutils iproute2 >/dev/null
cd /data; bad=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; bad=1; fi; }
for b in 1 2; do ip link add br$b type bridge; ip link set br$b up; done
for m in 1 2 3 4; do
	ip netns add n$m; ip -n n$m link set lo up
	for b in 1 2; do
		[ $m$b = 42 ] && continue
		ip link add p$m$b type veth peer name e$b netns n$m
		ip link set p$m$b master br$b up
		ip -n n$m addr add 10.9.$b.$m/24 dev e$b; ip -n n$m link set e$b up
	done
done
/t/sennit key cluster >key; chmod 600 key
for m in 1 2 3; do
	cat >n$m.toml <<T
name = "n$m"
cluster_key_file = "/data/key"
masters = ["n1=10.9.1.1:7700", "n2=10.9.1.2:7700", "n3=10.9.1.3:7700"]
data = "/data/n$m"
listen = "10.9.1.$m:7700"
[master]
down_wait = "5s"
scan_every = "5s"
[chunks]
disks = ["/data/d$m"]
replication_listen = "10.9.2.$m:7710"
T
done
run() { m=$1; shift; ip netns exec n$m /t/sennit run --config /data/n$m.toml "$@" >>/data/n$m.log 2>&1 & echo $! >/data/n$m.pid; }
for m in 1 2 3; do run $m; done
s() { ip netns exec n1 /t/sennit "$@" --config /data/n1.toml; }
# got N: MB that the three machines received on network N
got() { t=0; for m in 1 2 3; do t=$((t + $(ip netns exec n$m cat /sys/class/net/e$1/statistics/rx_bytes))); done; echo $((t / 1000000)); }
settled() { for i in $(seq 120); do s status >st 2>/dev/null && [ "$(grep -c ' up ' st)" = 3 ] && grep -q '^too few copies *0' st && grep -q '^just written *0' st && [ "$(awk '/ up /{print $NF}' st | sort -u | wc -l)" = 1 ] && return; sleep 0.5; done; cat st; }
settled; s bucket create --copies 3 --write-copies 2 demo
s status | grep "second network"
is "status shows the second network" "$(s status | grep -c 'On the second network: n1 (10.9.2.1:7710), n2 (10.9.2.2:7710), n3 (10.9.2.3:7710)')" 1
sed 's/^name.*/name = "n4"/; /^listen/d; /^data/d; /^\[/,$d' n1.toml >n4.toml
mkdir /a; nsenter --net=/run/netns/n4 /t/sennit mount --config /data/n4.toml --sync /a 2>mount.log &
for i in $(seq 100); do grep -q " /a fuse" /proc/mounts && break; sleep 0.1; done
write() { a1=$(got 1); a2=$(got 2); for i in 1 2 3 4; do head -c 25000000 /dev/urandom >/a/demo/$1$i; done; sync -f /a; settled; g1=$(($(got 1) - a1)); g2=$(($(got 2) - a2)); echo "note $1: 100 MB written, $g1 MB came in over the first network, $g2 MB over the second"; }
write both
is "the third copies go over the second network" "$((g1 >= 200 && g1 < 225 && g2 >= 100 && g2 < 115))" 1
ip link set br2 down
write down
is "over the first while the second is down" "$((g1 >= 300 && g1 < 340 && g2 < 2))" 1
is "which is said" "$(cat n?.log | grep -c "second network doesn't work" | sed 's/^[1-9][0-9]*$/yes/')" yes
ip link set br2 up; sleep 31
write again
is "and over the second when it is back" "$((g1 >= 200 && g1 < 225 && g2 >= 100 && g2 < 115))" 1
# A machine that lost its disk gets everything back.
kill $(cat n3.pid); sleep 1; rm -rf d3; a1=$(got 1); a2=$(got 2); run 3 --accept-new-disks; sleep 3; settled
g1=$(($(got 1) - a1)); g2=$(($(got 2) - a2)); echo "note a lost disk: $g1 MB over the first network, $g2 MB over the second"
is "a lost disk is made again over the second" "$((g2 >= 300 && g2 < 345 && g1 < 30))" 1
is "none is lost" "$(s status | awk '/no copy left/{print $NF}')" 0
# One machine without a second network.
kill $(cat n2.pid); sleep 1; sed -i '/^replication/d' n2.toml; run 2; sleep 3; settled
s status | grep "Not on it"
write mixed
is "without one on a machine, its copies go over the first" "$((g1 + g2 >= 300 && g1 + g2 < 340 && g1 > 220 && g2 > 5))" 1
exit $bad
