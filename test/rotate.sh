#!/bin/sh
# A cluster gets another cluster key while programs work on a mount and over S3,
# as docs/keys.md says it: the file goes from machine to machine, and each is
# restarted in turn, twice. Every part but the masters and one chunk server has a
# key of its own. One of them can't write its key file, and one doesn't run
# meanwhile. At the end the old key opens nothing. All in one container.
#   test/rotate.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-rotate-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/rotate.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 290 docker run --rm --privileged --memory 6g --cpus 4 --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/rotate.sh inside
	exit
fi

MOST=${MOST:-3} # seconds that a write may wait
fails=0
ok() { echo "ok $1"; }
bad() { echo "FAIL $1"; fails=1; }
is() { if [ "$2" = "$3" ]; then ok "$1"; else bad "$1: got '$2', want '$3'"; fi; }
has() { case $2 in *"$3"*) ok "$1" ;; *) bad "$1: '$3' isn't in '$2'" ;; esac; }
hasnt() { case $2 in *"$3"*) bad "$1: '$3' is in '$2'" ;; *) ok "$1" ;; esac; }
# What is given has a limit of its own, if it is a function of this script.
fails_() { w=$1; shift; if out=$("$@" 2>&1); then bad "$w: it worked"; else ok "$w"; fi; }
soon() { # SECONDS WHAT COMMAND...
	n=$1 what=$2; shift 2
	for i in $(seq $((n * 5))); do if "$@" >/dev/null 2>&1; then ok "$what (after $((i / 5)) s)"; return; fi; sleep 0.2; done
	bad "$what: not in $n s"
}
apk add -q rclone coreutils procps python3 util-linux
cd /data
/t/sennit dev --dir /data/dev --chunks 4 --disks 1 --s3 1 --nfs 0 >dev.out 2>&1 & dev=$!
for i in $(seq 200); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; tail -5 dev/*.log; exit 1; }
kill -9 $dev; wait $dev 2>/dev/null || true # it would end when one of the others does
s3=$(awk '$1 == "S3" {print $2; exit}' dev.out)
s() { timeout 20 /t/sennit "$@" --config /data/dev/admin.toml; }
run() { /t/sennit run --config /data/dev/$1.toml >>/data/dev/$1.log 2>&1 & }
stop() { p=$(pgrep -f "run --config [^ ]*/$1.toml") || return 0; kill $p; while kill -0 $p 2>/dev/null; do sleep 0.1; done; }
state() { s status >st 2>/dev/null; }
healthy() { state && [ "$(grep -cE ' (active|following) ' st)" = 3 ] && [ "$(grep -c ' up ' st)" = 4 ]; }
again() { stop $1; run $1; sleep 1; for i in $(seq 100); do healthy && return; sleep 0.3; done; bad "$1 isn't back"; cat st; }

# Each machine with the cluster key has a file of its own: the masters and c4.
stop c4; sed -i 's|^key_file = .*|cluster_key_file = "x"|' dev/c4.toml
for m in m1 m2 m3 c4; do cp dev/cluster.key $m.key; sed -i "s|^cluster_key_file = .*|cluster_key_file = \"/data/$m.key\"|" dev/$m.toml; done
cp dev/cluster.key old.key
for m in m1 m2 m3 c4; do again $m; done
s key revoke c4
s bucket create --copies 2 files; s user create --s3 files --mount files ann >ann.user
key=$(awk 'tolower($0) ~ /access/ {print $NF}' ann.user) secret=$(awk 'tolower($0) ~ /secret/ {print $NF; exit}' ann.user)
s3() { RCLONE_CONFIG_S_TYPE=s3 RCLONE_CONFIG_S_PROVIDER=Other RCLONE_CONFIG_S_ENDPOINT=$s3 RCLONE_CONFIG_S_ACCESS_KEY_ID=$key RCLONE_CONFIG_S_SECRET_ACCESS_KEY=$secret timeout 20 rclone --retries 1 --low-level-retries 2 "$@"; }
echo hello >hello; s3 copyto hello s:files/hello && ok "S3 works" || bad "S3"
# The mount's key file is one that can't be written, and the laptop is away.
cp dev/mount.key ro.key; mount --bind ro.key ro.key; mount -o remount,ro,bind ro.key
sed 's|^key_file = .*|key_file = "/data/ro.key"|' dev/mount.toml >ro.toml
s key create laptop --role mount --out laptop.key 2>/dev/null
sed 's|^key_file = .*|key_file = "/data/laptop.key"|' dev/mount.toml >laptop.toml
s user create --control --s3 files --mount files --secret-file hello tim >/dev/null 2>&1 || true
mkdir -p /a; /t/sennit mount --config ro.toml /a 2>mount.log &
for i in $(seq 100); do grep -q " /a fuse" /proc/mounts && break; sleep 0.1; done

cat >load.py <<'P'
import os, sys, time
most, n, longest, bad = float(sys.argv[1]), 0, 0, []
os.makedirs("/a/files/d", exist_ok=True)
while not os.path.exists("/data/enough"):
    t = time.time()
    try:
        with open(f"/a/files/d/{n}", "w") as f: f.write(f"content {n}"); f.flush(); os.fsync(f.fileno())
        if n % 3 == 0 and open(f"/a/files/d/{n//2}").read() != f"content {n//2}": bad.append(f"{n//2} is wrong")
        n += 1
    except Exception as e: bad.append(f"{time.strftime('%X')} {e!r}"); time.sleep(.1)
    longest = max(longest, time.time() - t); time.sleep(.01)
os.system("echo 3 >/proc/sys/vm/drop_caches")
wrong = [i for i in range(n) if open(f"/a/files/d/{i}").read() != f"content {i}"]
print(f"{'FAIL' if bad or wrong or n < 100 else 'ok'} {n} files written meanwhile are right: {bad[:4]} {wrong[:4]}")
print(f"{'ok' if longest <= most else 'FAIL'} the longest wait of a write was {longest:.2f} s")
P
python3 load.py $MOST >load.log 2>&1 & load=$!

m1() { timeout 20 /t/sennit "$@" --config /data/dev/m1.toml; }
fails_ "only with the cluster key" s key rotate
fails_ "nothing to finish yet" m1 key rotate --finish
is "  and the file is as it was" "$(cat m1.key)" "$(cat old.key)"
m1 key rotate >step1; has "the first step says who needs the file" "$(cat step1)" "m1, m2, m3, c4"
is "the file has two keys" "$(wc -l <m1.key)" 2; is "  the old one below" "$(tail -1 m1.key)" "$(cat old.key)"; is "  for its owner alone" "$(stat -c %a m1.key)" 600
fails_ "not twice" m1 key rotate
fails_ "not finished before it has begun" m1 key rotate --finish
cp m1.key two.key
again m1; again m2
is "masters without the file go on beside it" "$(wc -l <m2.key)" 1
for m in m2 m3 c4; do cat two.key >$m.key; done
again m2
# Only an active master with both keys knows that there is a change.
[ "$(awk '$3 == "active" {print $1}' st)" != m3 ] || { mv m3.key x; cp old.key m3.key; again m3; mv x m3.key; }
named() { state; grep "without the new key" st | grep -q "master m3"; }
soon 10 "the status names the master that is without" named
again m3; state; has "c4 has the cluster key too, and is named" "$(grep 'NEW CLUSTER' st)" "chunks c4"
fails_ "not finished while one is without" m1 key rotate --finish
has "  which says who" "$out" "c4"
again c4
left() { state; ! grep -q "$1" st; }
soon 75 "chunk servers and the S3 server took the new key by themselves" left "the key c1\|the key c2\|the key c3\|the key s3"
soon 20 "the S3 secrets are encrypted with the new key" left "S3 secrets"
has "the mount can't write its file" "$(grep 'NEW CLUSTER' st)" "the key mount (its file can't be written"
has "the laptop is away" "$(grep 'NEW CLUSTER' st)" "the key laptop"
fails_ "not finished while these would be shut out" m1 key rotate --finish
has "  which says who" "$out" "the key laptop"
is "c1's file has both" "$(grep -c 'BEGIN CERTIFICATE' dev/c1.key)" 2; is "  and its mode" "$(stat -c %a dev/c1.key)" 600
umount ro.key; /t/sennit key renew --config ro.toml; /t/sennit key renew --config laptop.toml
is "a second time there is nothing to do" "$(/t/sennit key renew --config laptop.toml)" "The key file is already up to date."
soon 10 "the status says that the old key can go" sh -c 'timeout 20 /t/sennit status --config /data/dev/admin.toml | grep -q "you can remove the old key"'
s3 cat s:files/hello >got; is "S3 works with the same secret" "$(cat got)" hello

m1 key rotate --finish >step2 && ok "the second step" || bad "the second step"
is "the file has the new key alone" "$(cat m1.key)" "$(head -1 two.key)"; is "the old one is kept beside it" "$(cat m1.key.old)" "$(cat old.key)"
for m in m2 m3 c4; do cp m1.key $m.key; done
for m in m2 c4 m1 m3; do again $m; done
state; hasnt "the change is over" "$(cat st)" "NEW CLUSTER KEY"
for k in old two; do sed "s|^key_file = .*|cluster_key_file = \"/data/$k.key\"|" dev/admin.toml >$k.toml; done
fails_ "the old cluster key opens nothing" timeout 20 /t/sennit status --config old.toml
sleep 65 # by now the parts that run have dropped it too
is "c1's file has the new one alone" "$(grep -c 'BEGIN CERTIFICATE' dev/c1.key)" 1
for p in c1 s31; do [ -f dev/$p.toml ] && again $p; done; ok "parts start again with their files"
s3 cat s:files/hello >got; is "S3 works after that" "$(cat got)" hello
mkdir -p /b; /t/sennit mount --config laptop.toml /b 2>laptop.log &
soon 10 "the laptop mounts again" grep -q hello /b/files/hello
is "gossip went over to the new key" "$(grep -l "gossip is encrypted with another key now" dev/*.log | tr '\n' ' ')" "dev/c4.log dev/m1.log dev/m2.log dev/m3.log "
grep -h "ERROR" dev/*.log mount.log | grep -v "key file" | cut -c1-200 | sort | uniq -c | head -5
touch enough; wait $load || fails=1
cat load.log; ! grep -q "^FAIL\|Traceback" load.log || fails=1
[ $fails = 0 ] || { cat st; grep -hE "WARN|ERROR" dev/*.log mount.log | cut -c1-240 | tail -30; }
exit $fails
