#!/bin/sh
# Three machines on a public (10.9.1) and a storage network (10.9.2), and a fourth
# with an NFS server of its own that is only on the public one, as a laptop would
# be. What masters and chunk servers send each other goes over the storage
# network, and over the public one while that is down. The cluster begins with all
# on the storage network, and is moved while it runs. In a container, about a minute.
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-network-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT; trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/network.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 280 docker run --rm --privileged --memory 4g --cpus 6 --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/network.sh inside
	exit
fi
apk add -q coreutils iproute2 tcpdump nfs-utils >/dev/null
cd /data; bad=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; bad=1; fi; }
for b in 1 2; do ip link add br$b type bridge; ip link set br$b up; done
for m in 1 2 3 4 5; do
	ip netns add n$m; ip -n n$m link set lo up
	for b in 1 2; do
		[ $m$b = 42 ] && continue
		ip link add p$m$b type veth peer name e$b netns n$m
		ip link set p$m$b master br$b up
		ip -n n$m addr add 10.9.$b.$m/24 dev e$b; ip -n n$m link set e$b up
	done
done
/t/sennit key cluster >key; chmod 600 key
# conf MACHINE NETWORK [STORAGE NETWORK]: where it listens
conf() {
	cat >n$1.toml <<-T
	name = "n$1"
	cluster_key_file = "/data/key"
	masters = ["n1=10.9.$2.1:7700", "n2=10.9.$2.2:7700", "n3=10.9.$2.3:7700"]
	data = "/data/n$1"
	listen = "10.9.$2.$1:7700"
	$([ -z "${3:-}" ] || echo "storage_listen = \"10.9.$3.$1:7700\"")
	[master]
	down_wait = "5s"
	scan_every = "5s"
	[chunks]
	disks = ["/data/d$1"]
	T
}
run() { m=$1; shift; ip netns exec n$m /t/sennit run --config /data/n$m.toml "$@" >>/data/n$m.log 2>&1 & echo $! >/data/n$m.pid; }
stop() { kill $(cat n$1.pid); while kill -0 $(cat n$1.pid) 2>/dev/null; do sleep 0.1; done; }
s() { timeout 20 ip netns exec n1 /t/sennit "$@" --config /data/n1.toml; }
# got N: MB that the three machines received on network N
got() { t=0; for m in 1 2 3; do t=$((t + $(ip netns exec n$m cat /sys/class/net/e$1/statistics/rx_bytes))); done; echo $((t / 1000000)); }
settled() { for i in $(seq 60); do s status >st 2>/dev/null && [ "$(grep -cE ' (active|following) ' st)" = 3 ] && [ "$(grep -c ' up ' st)" = 3 ] && grep -q '^too few copies *0' st && grep -q '^just written *0' st && [ "$(awk '/ up /{print $NF}' st | sort -u | wc -l)" = 1 ] && return; sleep 0.5; done; echo "FAIL not settled"; bad=1; cat st; exit 1; }

for m in 1 2 3; do conf $m 2; run $m; done
settled; s bucket create --copies 3 --write-copies 2 demo >/dev/null
# Each machine gets its public address, and keeps the old one for storage.
for m in 1 2 3; do conf $m 1 2; stop $m; run $m; settled; done
for m in 1 2 3; do s master add n$m=10.9.1.$m:7700 >added 2>&1 || { echo "FAIL moving n$m"; cat added; bad=1; }; done
# Until they start again they look for each other's gossip at the old addresses too.
for m in 1 2 3; do stop $m; run $m; settled; done
is "a running cluster was moved: masters" "$(s master list | grep -c '10\.9\.1\.')" 3
is "and chunk servers" "$(s status | grep -c 'chunk server n[123] (10.9.2')" 1
s status | grep "storage network"

# The laptop: only the public network, and a user's token.
s user create laptop --mount demo >/dev/null; s user token laptop --out /data/laptop.token >/dev/null
cat >n4.toml <<T
name = "laptop"
key_file = "/data/laptop.token"
masters = ["n1=10.9.1.1:7700", "n2=10.9.1.2:7700", "n3=10.9.1.3:7700"]
data = "/data/n4"
listen = "127.0.0.1:7700"
[nfs]
listen = "127.0.0.1:2049"
T
run 4; mkdir /a
for i in $(seq 40); do nsenter --net=/run/netns/n4 timeout 10 mount -t nfs -o vers=4.0,proto=tcp,port=2049,hard 127.0.0.1:/demo /a 2>mount.log && break; sleep 0.5; done
grep -q " /a nfs" /proc/mounts && echo "ok it mounts over its own NFS server" || { echo "FAIL no mount"; cat mount.log n4.log; exit 1; }

# What goes over the storage network, and who talks to chunk servers on the public one.
tcpdump -i br1 -nn -w pub.pcap 'tcp port 7700' 2>/dev/null & d1=$!
tcpdump -i br2 -nn -w sto.pcap 2>/dev/null & d2=$!
sleep 1
write() { a1=$(got 1); a2=$(got 2); for i in 1 2 3 4; do head -c 25000000 /dev/urandom >/a/$1$i; done; sync -f /a; settled; g1=$(($(got 1) - a1)); g2=$(($(got 2) - a2)); echo "note $1: 100 MB written, $g1 MB came in over the public network, $g2 MB over the storage network"; }
write both; cat /a/both* | sha256sum >sum
is "the laptop sends over the public network, all else goes over the storage network" "$((g1 + g2 >= 300 && g1 + g2 < 340 && g2 >= 100))" 1
kill $d1 $d2; wait $d1 $d2 2>/dev/null || true
is "nothing of the laptop is on the storage network" "$(tcpdump -nn -r sto.pcap 'host 10.9.1.4' 2>/dev/null | wc -l)" 0
is "only its port is used there" "$(tcpdump -nn -r sto.pcap 'ip and not tcp port 7700' 2>/dev/null | wc -l)" 0
tcpdump -nn -r sto.pcap 'ip and not tcp port 7700' 2>/dev/null | head -5
# What the machines send each other on the public network: gossip, and what their
# own gateways ask. The log of the masters would be in it otherwise.
big=$(tcpdump -nn -r pub.pcap 'not host 10.9.1.4' 2>/dev/null | sed -n 's/.*length \([0-9]*\).*/\1/p' | awk '{s += $1} END {print int(s / 1000000)}')
echo "note $big MB between the three machines on the public network meanwhile"
is "no chunks between the machines on the public network" "$((big < 5))" 1
# Small files make many entries in the log, and little else.
logs() { # bytes between the masters on network $1, while small files are written
	tcpdump -i br$1 -nn -w log$1.pcap 'tcp port 7700 and not host 10.9.1.4' 2>/dev/null & d=$!; sleep 1
	for i in $(seq 300); do echo $i >/a/small$1-$i; done; sync -f /a; sleep 1; kill $d; wait $d 2>/dev/null || true
	tcpdump -nn -r log$1.pcap 2>/dev/null | sed -n 's/.*length \([0-9]*\).*/\1/p' | awk '{s += $1} END {print int(s / 1000)}'
}
k1=$(logs 1); k2=$(logs 2); echo "note 300 small files: $k1 KB between the machines on the public network, 300 more: $k2 KB on the storage network"
is "the log of the masters goes over the storage network" "$((k1 < 50 && k2 > 300))" 1

# How long writes wait when the storage network fails: a file is made every 50 ms.
( while [ ! -e /data/enough ]; do b=$(date +%s%N); echo x >/a/tick; sync /a/tick; e=$(date +%s%N); echo $(((e - b) / 1000000)); sleep 0.05; done ) >ticks & ticks=$!
sleep 1; ip link set br2 down; sleep 12; touch enough; wait $ticks
echo "note when the storage network failed, the longest write took $(sort -n ticks | tail -1) ms"; grep -h "active\|election" n[123].log | tail -n 3
is "and no write waited over 15 s" "$(($(sort -n ticks | tail -1) < 15000))" 1
write down
is "over the public one while the storage network is down" "$((g1 >= 300 && g1 < 350 && g2 < 2))" 1
is "which is said" "$(cat n?.log | grep -c "can't connect over the storage network" | sed 's/^[1-9][0-9]*$/yes/')" yes
ip link set br2 up; sleep 8
write again
is "and back when it works" "$((g2 >= 100))" 1
# A machine that lost its disk gets everything back.
stop 3; rm -rf d3; a1=$(got 1); a2=$(got 2); run 3 --accept-new-disks; sleep 3; settled
g1=$(($(got 1) - a1)); g2=$(($(got 2) - a2)); echo "note a lost disk: $g1 MB over the public network, $g2 MB over the storage network"
is "a lost disk is made again over the storage network" "$((g2 >= 300 && g2 < 345 && g1 < 30))" 1
# One that starts before it has its address on the storage network, as when it boots.
stop 3; ip -n n3 addr del 10.9.2.3/24 dev e2; was=$(wc -l <n3.log); run 3; sleep 1; settled
new() { tail -n +$((was + 1)) n3.log | grep -c "$1"; }
is "it starts without its storage address" "$(kill -0 $(cat n3.pid) && new "doesn't have its address on the storage network yet")" 1
a2=$(ip netns exec n3 cat /sys/class/net/e2/statistics/rx_bytes)
ip -n n3 addr add 10.9.2.3/24 dev e2; sleep 8
is "and uses it once it is there" "$(new "address on the storage network is there now")" 1
is "where the others reach it" "$(ip netns exec n1 timeout 2 nc -z 10.9.2.3 7700 && echo yes)" yes
write late
is "with the chunks it gets" "$((($(ip netns exec n3 cat /sys/class/net/e2/statistics/rx_bytes) - a2) / 1000000 > 20))" 1
# One machine that isn't on the storage network.
stop 2; conf 2 1; run 2; sleep 3; settled
s status | grep "Not on it"
write mixed
is "one without it works over the public one" "$((g1 + g2 >= 300 && g1 + g2 < 340 && g2 > 5))" 1
# A machine with only a chunk server, a key of its own and the storage addresses of
# the masters.
s key create n5 --role chunks --out /data/n5.key >/dev/null
cat >n5.toml <<T
name = "n5"
key_file = "/data/n5.key"
masters = ["n1=10.9.2.1:7700", "n3=10.9.2.3:7700"]
data = "/data/n5"
listen = "10.9.1.5:7700"
storage_listen = "10.9.2.5:7700"
[chunks]
disks = ["/data/d5"]
T
# n2 isn't on the storage network, so it is left out of this
tcpdump -i br1 -nn -w five.pcap 'tcp port 7700 and host 10.9.1.5 and (host 10.9.1.1 or host 10.9.1.3)' 2>/dev/null & d=$!
sleep 1; run 5; for i in $(seq 40); do s status | grep -q '^n5 .* up ' && break; sleep 0.5; done; sleep 6
for i in 1 2 3; do head -c 10000000 /dev/urandom >/a/five$i; done; sync -f /a; sleep 3; kill $d; wait $d 2>/dev/null || true
is "a chunk server with its own key is on the storage network" "$(s status | grep -c 'chunk server n5 (10.9.2.5:7700)')" 1
is "it stores chunks" "$([ "$(s status | awk '/^n5 /{print $NF}')" -gt 0 ] && echo yes)" yes
is "it and the others on that network never talk over the public one" "$(tcpdump -nn -r five.pcap 2>/dev/null | wc -l)" 0
is "none is lost" "$(s status | awk '/no copy left/{print $NF}')" 0
echo 3 >/proc/sys/vm/drop_caches
is "the laptop reads what it wrote" "$(cat /a/both* | sha256sum)" "$(cat sum)"
umount /a; [ $bad = 0 ] && echo PASS || tail -n 4 n?.log
exit $bad
