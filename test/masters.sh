#!/bin/sh
# A cluster that begins as one process on one machine, and grows and shrinks
# while files are written: to 3 masters and 3 chunk servers, then the first
# machine is lost for good and replaced, then back to one master. All in one
# container, each machine an address. In the end every file that was
# acknowledged has to be there.
#   test/masters.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-masters-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/masters.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 290 docker run --rm --privileged --cpus 4 --memory 4g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/masters.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q python3 coreutils procps iproute2
cd /data
/t/sennit key cluster >key
for i in 1 2 3 4; do ip addr add 10.9.0.$i/32 dev lo; done
# conf N MASTERS: a machine with a master and a chunk server
conf() {
	mkdir -p n$1/disk
	cat >n$1.toml <<-T
	name = "n$1"
	cluster_key_file = "key"
	masters = [$2]
	data = "n$1"
	listen = "10.9.0.$1:7000"
	[master]
	down_wait = "5s"
	scan_every = "5s"
	[chunks]
	disks = ["n$1/disk"]
	T
}
run() { /t/sennit run --config n$1.toml >>n$1.log 2>&1 & }
s() { c=$1; shift; timeout 100 /t/sennit "$@" --config n$c.toml; }
names() { s $1 master list | cut -d= -f1 | sort | tr '\n' ' '; }
# until SECONDS WHAT COMMAND...
until_ok() {
	n=$1 what=$2; shift 2
	for i in $(seq $((n * 2))); do "$@" >/dev/null 2>&1 && { echo "ok $what (after $((i / 2)) s)"; return; }; sleep 0.5; done
	echo "FAIL $what: not in $n s"; fails=1; s 2 status || true; tail -n 8 n?.log
}
active() { s $1 status | awk '$3 == "active" {print $1}'; }
# healthy N COUNT: that many masters and chunk servers, all with what they should have
healthy() {
	s $1 status >st || return 1
	[ "$(grep -cE ' (active|following) ' st)" = $2 ] && [ "$(grep -c ' up ' st)" = $3 ] && [ "$(awk '/^too few copies/ {print $NF}' st)" = 0 ]
}

conf 1 '"n1=10.9.0.1:7000"'; run 1
until_ok 20 "one machine is enough" healthy 1 1 1
is "it says that nothing is there twice" "$(s 1 status | grep -c '^NO REDUNDANCY')" 2
s 1 bucket create files
is "a bucket gets one copy" "$(s 1 bucket list | awk '$1 == "files" {print $2}')" 1

# The mount only knows the first master.
mkdir /a; /t/sennit mount --config n1.toml --sync /a 2>mount.log &
for i in $(seq 100); do grep -q " /a fuse" /proc/mounts && break; sleep 0.1; done
cat >write.py <<'P'
import hashlib, os, time
done = open("/data/written", "w"); longest = 0
i = 0
while not os.path.exists("/data/enough"):
    data = os.urandom(20000 + i % 7 * 1000); t = time.time()
    name = f"files/d{i // 200}/{i}"
    os.makedirs("/a/" + os.path.dirname(name), exist_ok=True)
    with open("/a/" + name, "wb") as f:
        f.write(data); f.flush(); os.fsync(f.fileno())
    took = time.time() - t
    if took > longest: longest = took; open("/data/longest", "w").write("%.1f" % took)
    print(name, hashlib.sha256(data).hexdigest(), file=done, flush=True)
    i += 1; time.sleep(0.01)
P
python3 write.py 2>write.err & w=$!
sleep 3

# Growing. The new ones know only the first.
for i in 2 3; do conf $i '"n1=10.9.0.1:7000"'; echo "advertise = \"10.9.0.$i:7000\"" | cat - n$i.toml >x; mv x n$i.toml; run $i; done
answers() { nc -z -w 1 10.9.0.$1 7000; }
until_ok 30 "a second one answers" answers 2; until_ok 30 "a third one answers" answers 3
is "new ones wait to be added" "$(names 1)" "n1 "
s 1 master add n2=10.9.0.2:7000; is "a second master" "$(names 1)" "n1 n2 "
s 1 master add n3=10.9.0.3:7000; is "a third" "$(names 1)" "n1 n2 n3 "
s 1 bucket set files --copies 3
until_ok 40 "3 masters, 3 chunk servers and 3 copies" healthy 1 3 3
is "nothing is there only once" "$(s 1 status | grep -c '^NO REDUNDANCY')" 0
sleep 2; echo "note $(wc -l <written) files written so far"

# The first machine burns.
pkill -9 -f 'run --config n1.toml'; rm -rf n1 n1.toml; before=$(wc -l <written)
conf 4 '"n2=10.9.0.2:7000", "n3=10.9.0.3:7000"'; echo 'advertise = "10.9.0.4:7000"' | cat - n4.toml >x; mv x n4.toml
s 4 master remove --yes n1; is "one that is gone can be removed" "$(names 4)" "n2 n3 "
run 4; until_ok 30 "one in its place answers" answers 4
s 4 master add n4=10.9.0.4:7000; is "and replaced" "$(names 4)" "n2 n3 n4 "
until_ok 60 "its chunk server can be forgotten" s 4 server forget n1
until_ok 60 "all copies are made again" healthy 4 3 3
sleep 1; is "writes went on" "$(($(wc -l <written) > before + 50))" 1

# Its configuration still names nobody but the machine that is gone.
pkill -f 'run --config n2.toml'; sleep 2; run 2
until_ok 40 "one whose configuration is out of date starts" healthy 4 3 3

# Shrinking, the active one first.
a=$(active 4); s 4 master remove --yes $a; is "the active one hands over" "$(names 4 | grep -c $a)" 0
until_ok 30 "2 masters" healthy 4 2 3
a=$(active 4); s 4 master remove --yes $a; is "down to one" "$(names 4 | wc -w)" 1
until_ok 30 "1 master" healthy 4 1 3
last=$(names 4)
s 4 master remove --yes $last 2>err && r=removed || r=refused; is "the last one stays" "$r" refused
# And one of the removed ones comes back, with the data it had.
s 4 master add $a=10.9.0.${a#n}:7000; is "a removed one can be added again" "$(names 4 | wc -w)" 2
until_ok 30 "2 masters again" healthy 4 2 3
before=$(wc -l <written); sleep 3; is "writes still go on" "$(($(wc -l <written) > before + 20))" 1

touch enough; wait $w && r=0 || r=$?; is "no write failed" "$r" 0; cat write.err
echo "note $(wc -l <written) files, the longest took $(cat longest) s"
# Read by another mount, so not from memory.
mkdir /c; /t/sennit mount --config n4.toml /c 2>mount2.log &
for i in $(seq 100); do grep -q " /c fuse" /proc/mounts && break; sleep 0.1; done
cat >check.py <<'P'
import hashlib
bad = n = 0
for l in open("/data/written"):
    name, want = l.split(); n += 1
    try: ok = hashlib.sha256(open("/c/" + name, "rb").read()).hexdigest() == want
    except OSError as e: ok = False; print(e)
    bad += not ok
print(n, "files,", bad, "bad")
P
r=$(python3 check.py | tail -1); is "every file that was acknowledged is there" "${r#*, }" "0 bad"
until_ok 20 "all chunks are looked through" sh -c "/t/sennit status --config n4.toml | grep -q '^no copy left'"
is "no chunk is lost" "$(s 4 status | awk '/no copy/ {print $NF}')" 0
[ $fails = 0 ] || { for i in 2 3 4; do echo "--- n$i"; tail -n 25 n$i.log; done; echo --- mount; tail -5 mount.log; }
exit $fails
