# To be read by other tests, in their container, after "sennit dev --dir /data/dev"
# has made the configurations and has ended. Starts that cluster with each master
# at an address of its own, as if on a machine of its own: else the masters don't
# keep small changes themselves. The keys went with the data of the masters, so the
# cluster key is used. It begins empty, with a bucket demo.
for n in 1 2 3; do
	p=$(sed -n 's/^listen = .*:\([0-9]*\)".*/\1/p' /data/dev/m$n.toml | head -1)
	sed -i "s/127\.0\.0\.1:$p/127.0.0.1$n:$p/g" /data/dev/*.toml
done
sed -i 's|^key_file = .*|cluster_key_file = "/data/dev/cluster.key"|' /data/dev/*.toml
rm -rf /data/dev/m?/ /data/dev/c?/
for i in m1 m2 m3 c1 c2 c3 c4; do
	[ ! -e /data/dev/$i.toml ] || /t/sennit run --config /data/dev/$i.toml >>/data/dev/$i.log 2>&1 &
done
for i in $(seq 100); do /t/sennit status --config /data/dev/m1.toml 2>/dev/null | grep -q "last full check [0-9n]" && break; sleep 0.3; done
/t/sennit bucket create --config /data/dev/m1.toml demo >/dev/null
