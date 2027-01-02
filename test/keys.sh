#!/bin/sh
# A cluster with a key for each part, in a container of its own: what a mount and
# an S3 server that are held to some buckets can and can't do, also with requests
# that no honest client sends, what is left of a revoked key, keys of other
# clusters, and parts that still have the cluster key among the others.
#   test/keys.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-keys-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	arch=$(docker version -f '{{.Server.Arch}}')
	CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$tmp/sennit" ./cmd/sennit
	CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$tmp/keys" ./test/keys
	cp test/keys.sh "$tmp/"
	timeout 280 docker run --rm --privileged --memory 6g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/keys.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
has() { case $2 in *"$3"*) echo "ok $1" ;; *) echo "FAIL $1: '$3' isn't in '$2'"; fails=1 ;; esac; }
# limited runs a command, or a function of this script, which timeout can't.
limited() {
	case $(type "$1") in *function*) ;; *) timeout 20 "$@"; return ;; esac
	"$@" & l=$!; (sleep 20; kill $l) >/dev/null 2>&1 & w8=$!
	r=0; wait $l || r=$?; kill $w8 2>/dev/null; return $r
}
fails_() { w=$1; shift; if out=$(limited "$@" 2>&1); then echo "FAIL $w: it worked"; fails=1; elif [ $? = 124 ]; then echo "FAIL $w: it hangs"; fails=1; else echo "ok $w"; fi; }
# soon SECONDS WHAT COMMAND...
soon() {
	n=$1 what=$2; shift 2
	for i in $(seq $((n * 5))); do if "$@" >/dev/null 2>&1; then echo "ok $what (after $((i / 5)) s)"; return; fi; sleep 0.2; done
	echo "FAIL $what: not in $n s"; fails=1
}
not() { ! "$@"; }
apk add -q rclone coreutils procps python3 util-linux curl
cd /data
/t/sennit dev --dir /data/dev --chunks 4 --disks 1 --s3 2 --nfs 1 >dev.out 2>&1 & dev=$!
for i in $(seq 200); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; tail -5 dev/*.log; exit 1; }
kill -9 $dev; wait $dev 2>/dev/null || true # it would end when one of the others does
s() { /t/sennit "$@" --config /data/dev/admin.toml; }
run() { /t/sennit run --config /data/dev/$1.toml >>/data/dev/$1.log 2>&1 & }
up() { # folder, configuration: mounts
	mkdir -p $1; /t/sennit mount --config $2 $1 2>>/data/mount$(echo $1 | tr / -).log &
	for i in $(seq 100); do grep -q " $1 fuse" /proc/mounts && ls $1 >/dev/null 2>&1 && return; sleep 0.1; done
	echo "FAIL mount $1"; cat /data/mount*.log; exit 1
}
with() { sed "s|^key_file = .*|key_file = \"/data/$1.key\"|" dev/mount.toml >$1.toml; } # a configuration with this key

is "no part but the masters has the cluster key" "$(grep -l cluster_key_file dev/*.toml | tr '\n' ' ')" "dev/m1.toml dev/m2.toml dev/m3.toml "
for b in mine readonly other; do s bucket create --copies 2 $b; done
up /all dev/mount.toml
for b in mine readonly other; do mkdir /all/$b/d; echo "content of $b" >/all/$b/d/file; echo top >/all/$b/top; done; sync

s key create laptop --role mount --bucket mine --bucket readonly:ro --out laptop.key 2>/dev/null
is "a key's file is for its owner alone" "$(stat -c %a laptop.key)" 600
has "it is listed with its buckets" "$(s key list | grep ^laptop)" "mine, readonly:ro"
fails_ "no second key of the name" s key create laptop --role mount --out again.key; is "  and no file" "$(ls again.key 2>/dev/null)" ""
fails_ "never over a file" s key create other --role mount --out laptop.key
has "  which is as it was" "$(cat laptop.key)" "PRIVATE KEY"
fails_ "no buckets for a chunk server's" s key create c9 --role chunks --bucket mine
fails_ "no role, no key" s key create x --role nothing --out x.key
s key create viewer --role mount --bucket readonly:ro --out viewer.key 2>/dev/null
with laptop; with viewer
up /lim laptop.toml; up /view viewer.toml

is "a limited mount shows its buckets" "$(ls /lim | tr '\n' ' ')" "mine readonly "
is "  and one for reading its own" "$(ls /view)" readonly
is "it reads both" "$(cat /lim/mine/d/file /lim/readonly/d/file /view/readonly/d/file)" "content of mine
content of readonly
content of readonly"
echo new >/lim/mine/new; mv /lim/mine/new /lim/mine/d/new; ln /lim/mine/d/new /lim/mine/hard; sync -f /lim/mine
is "it writes where it may" "$(cat /all/mine/hard)" new
head -c 20000000 /dev/urandom >big; cp big /lim/mine/big; sync -f /lim/mine; is "  also a big file" "$(md5sum </all/mine/big)" "$(md5sum <big)"
i=0; mkdir /lim/mine/many; while [ $i -lt 500 ]; do echo $i >/lim/mine/many/$i; i=$((i + 1)); done; sync -f /lim/mine; is "  and many small ones" "$(cat /all/mine/many/* | wc -l)" 500
flock /lim/mine/top true; is "  and locks" $? 0
fails_ "another bucket isn't there" ls /lim/other
fails_ "  not to be written either" sh -c 'echo x >/lim/other/x'
for m in /lim /view; do
	f=$m/readonly
	fails_ "$m: nothing new where it may only read" sh -c "echo x >$f/x && sync -f $f"
	fails_ "$m:   no folder" mkdir $f/x
	fails_ "$m:   no change of content" sh -c "echo x >>$f/top && sync -f $f"
	fails_ "$m:   nor of permissions" chmod 777 $f/top
	fails_ "$m:   nor times" touch $f/top
	fails_ "$m:   nor name" mv $f/top $f/x
	fails_ "$m:   nor deleted" rm $f/top
	fails_ "$m:   nor locked" flock -n $f/top true
done
fails_ "nothing moves there from its own" mv /lim/mine/top /lim/readonly/moved
is "all is as it was" "$(cd /all/readonly && ls -A | tr '\n' ' '; cat top)" "d top top"
is "there is room to be seen" "$(stat -f -c %b /lim | grep -c '^[1-9]')" 1

/t/keys try dev/admin.toml laptop.toml other top || fails=1
/t/keys try dev/admin.toml viewer.toml other top || fails=1
/t/keys foreign dev/admin.toml || fails=1
is "the other bucket is as it was" "$(cd /all/other && ls -A | tr '\n' ' '; cat top)" "d top top"
fails_ "a mount's key isn't for the command line" /t/sennit user list --config laptop.toml
sleep 1; for x in c1 s3-1 nfs-1; do /t/keys members dev/admin.toml | grep "^$x " || true; done >there
is "parts with keys of their own are seen" "$(tr '\n' ' ' <there)" "c1 chunks Alive s3-1 s3 Alive nfs-1 nfs Alive "


# Keys of another cluster.
/t/sennit key cluster >foreign.cluster
sed 's|^key_file = .*|cluster_key_file = "/data/foreign.cluster"|' dev/admin.toml >foreign.toml
fails_ "another cluster's key" /t/sennit status --config foreign.toml

# An S3 server that is held to a bucket.
s user create anna --s3 mine --mount mine >anna.user; s user create ben --s3 "*" --mount "*" >ben.user
s key create gate --role s3 --bucket mine --out gate.key 2>/dev/null
cat >gate.toml <<-T
name = "gate"
key_file = "/data/gate.key"
$(grep ^masters dev/s3-1.toml)
data = "/data/gate"
listen = "127.0.0.1:7950"
[s3]
listen = "127.0.0.1:7960"
T
/t/sennit run --config gate.toml >gate.log 2>&1 &
at() { # port, user, rclone's arguments
	port=$1 key=$(sed -n 's/^access key *//p' $2.user) secret=$(sed -n 's/^secret key *//p' $2.user); shift 2
	RCLONE_CONFIG=/dev/null RCLONE_CONFIG_S_TYPE=s3 RCLONE_CONFIG_S_PROVIDER=Other RCLONE_CONFIG_S_ENDPOINT=http://127.0.0.1:$port \
		RCLONE_CONFIG_S_ACCESS_KEY_ID=$key RCLONE_CONFIG_S_SECRET_ACCESS_KEY=$secret timeout 20 rclone --retries 1 --low-level-retries 1 "$@"
}
soon 20 "a limited S3 server serves a user of its bucket" at 7960 anna cat S:mine/d/file
is "  writes" "$(at 7960 anna copyto big S:mine/s3big && md5sum </all/mine/s3big)" "$(md5sum <big)"
is "a user of all buckets is served elsewhere" "$(at 7790 ben cat S:other/top)" top
fails_ "  but not there" at 7960 ben cat S:mine/top
fails_ "it makes no buckets" at 7960 anna mkdir S:fresh
fails_ "  nor deletes any" at 7960 anna rmdir S:mine; has "    as they may not" "$out" "AccessDenied"
is "  which is still there" "$(cat /all/mine/top)" top

# A web UI with its own key does all that one can do.
s key create web --role ui --out web.key 2>/dev/null
cat >web.toml <<-T
name = "web"
key_file = "/data/web.key"
$(grep ^masters dev/s3-1.toml)
data = "/data/web"
listen = "127.0.0.1:7970"
[ui]
listen = "127.0.0.1:7980"
password = "for this test"
T
/t/sennit run --config web.toml >web.log 2>&1 &
ui() { m=$1 p=$2; shift 2; curl -skf -b jar -c jar -X $m -H "X-SennitFS: 1" -H "Content-Type: application/json" "$@" "https://127.0.0.1:7980/api/$p"; }
soon 20 "a web UI with its own key" ui POST login -d '{"name":"admin","password":"for this test"}'
has "  shows the servers" "$(ui GET overview)" '"c1"'
has "  and who is there" "$(ui GET overview)" '"gate"'
has "  the buckets" "$(ui GET buckets)" other
is "  gives files" "$(ui GET "buckets/other/download?path=top")" top
has "  makes users" "$(ui POST users -d '{"name":"carl","grants":[{"bucket":"mine","write":true}],"mounts":[{"bucket":"mine","write":true}]}')" secret
is "  and buckets" "$(ui POST buckets -d '{"name":"fromui","copies":2}' >/dev/null && s bucket list | grep -c ^fromui)" 1
ui DELETE buckets/fromui >/dev/null && is "  and deletes them" "$(s bucket list | grep -c ^fromui)" 0
fails_ "  but its key makes no keys" /t/sennit key list --masters m1=127.0.0.1:7700 --key-file web.key

# Rights change without a new file.
s key allow laptop --bucket mine:ro --bucket other
is "what is allowed now is there at once" "$(cat /lim/other/d/file)" "content of other"
echo y >/lim/other/y; sync -f /lim/other; is "  to be written" "$(cat /all/other/y)" y
fails_ "what isn't any more is refused" sh -c 'echo x >/lim/mine/x && sync -f /lim/mine'
fails_ "  or gone" cat /lim/readonly/top
fails_ "all buckets only when asked for" s key allow laptop
s key allow laptop --all-buckets; is "all buckets" "$(ls /lim | tr '\n' ' ')" "demo mine other readonly "
s key allow laptop --bucket mine
# It loses the right to write while it holds a folder and makes files there.
mkdir /lim/mine/busy; sync -f /lim/mine
( i=0; while [ $i -lt 3000 ]; do echo $i >/lim/mine/busy/$i || break; i=$((i + 1)); done ) 2>/dev/null & busy=$!
sleep 0.7; s key allow laptop --bucket mine:ro
is "a folder it was filling opens for others" "$(timeout 15 ls /all/mine/busy >/dev/null && echo yes)" yes
fails_ "  and it makes no more there" sh -c 'echo x >/lim/mine/busy/more && sync -f /lim/mine'
is "  others do" "$(echo x | timeout 15 tee /all/mine/busy/others)" x
wait $busy || true
s key allow laptop --bucket mine
is "with the right back it goes on" "$(echo x >/lim/mine/busy/again && sync -f /lim/mine && timeout 15 cat /all/mine/busy/again)" x

# An old configuration among the new ones: the cluster key does for any part.
stop() { pkill -f "run --config /data/dev/$1.toml" || true; while pgrep -f "run --config /data/dev/$1.toml" >/dev/null; do sleep 0.1; done; }
stop c1; sed 's|^key_file = .*|cluster_key_file = "/data/dev/cluster.key"|' dev/c1.toml >c1.old; cp dev/c1.toml c1.new; cp c1.old dev/c1.toml; run c1
is_up() { s status | grep -Eq "^$1 .* up "; }
soon 20 "a chunk server with the cluster key among the others" is_up c1
cat big >/lim/mine/big2; sync -f /lim/mine; is "  is used" "$(md5sum </all/mine/big2)" "$(md5sum <big)"
stop c1; cp c1.new dev/c1.toml; run c1; soon 20 "  and with its own again" is_up c1
sed 's|^key_file = .*|key_file = "/data/dev/c2.key"|' dev/c3.toml >wrong.toml; stop c3
has "a chunk server with another's key says why it can't start" "$(timeout 10 /t/sennit run --config wrong.toml 2>&1)" "has to have its name"
run c3; soon 20 "  and starts with its own" is_up c3
sed 's|^cluster_key_file = .*|key_file = "/data/dev/admin.key"|; s|^data = .*|data = "/data/m9"|; s|^name = .*|name = "m9"|' dev/m2.toml >nokey.toml
has "a master without the cluster key says so" "$(timeout 10 /t/sennit run --config nokey.toml 2>&1)" "a master needs the cluster key"
has "both keys are one too many" "$(/t/sennit status --config dev/admin.toml --cluster-key-file dev/cluster.key --key-file dev/admin.key 2>&1 || true)" "both given"
s master backup copy1 >/dev/null; is "an admin's key does for a copy of the metadata" "$(head -c 6 copy1 | wc -c)" 6

# A master fails while limited clients write.
active=$(s status | awk '$3 == "active" {print $1}')
( i=0; while [ $i -lt 200 ]; do echo $i >/lim/mine/many/m$i || echo failed; i=$((i + 1)); sleep 0.02; done; sync -f /lim/mine ) >during 2>&1 & busy=$!
sleep 1; pkill -9 -f "run --config /data/dev/$active.toml"; echo "killed $active"
wait $busy || true
is "nothing is lost when a master fails" "$(cat during; cat /all/mine/many/m* | wc -l)" 200
fails_ "the next one knows the rights" cat /lim/other/top
fails_ "  also those for reading" sh -c 'echo x >/view/readonly/x && sync -f /view/readonly'
run $active

# A user's token: mounts with the user's buckets, and an NFS server.
echo "looking at it" >view.password
s user create --s3 mine,readonly:ro --mount mine,readonly:ro --ui read --password-file view.password tom >/dev/null
s user token tom --out tom.key 2>/dev/null; is "a token is one line" "$(wc -l <tom.key)" 1
with tom; up /tom tom.toml
is "a token's mount has the user's buckets" "$(ls /tom | tr '\n' ' ')" "mine readonly "
echo t >/tom/mine/tom; sync -f /tom/mine; is "  writes where the user may" "$(cat /all/mine/tom)" t
fails_ "  and nowhere else" sh -c 'echo x >/tom/readonly/x && sync -f /tom/readonly'
fails_ "  nor makes a bucket" /t/sennit bucket create --copies 1 toms --config tom.toml
s user access tom --s3 readonly --mount readonly --ui read
fails_ "the user's rights are taken away, and so are the token's" cat /tom/mine/top
given() { echo t >/tom/readonly/tom && sync -f /tom/readonly && [ "$(cat /all/readonly/tom)" = t ]; }
soon 3 "  new ones count as soon as the mount has heard of them" given
cat >tomnfs.toml <<-T
name = "tomnfs"
key_file = "/data/tom.key"
$(grep ^masters dev/s3-1.toml)
data = "/data/tomnfs"
listen = "127.0.0.1:7951"
[nfs]
listen = "127.0.0.1:7961"
T
/t/sennit run --config tomnfs.toml >tomnfs.log 2>&1 &
soon 20 "an NFS server takes a token" grep -q "nfs is ready" tomnfs.log
login() { curl -sk -o /dev/null -w '%{http_code}' -c $1.jar -H "X-SennitFS: 1" -H "Content-Type: application/json" -d "$2" https://127.0.0.1:7980/api/login; }
api() { curl -sk -o /dev/null -w '%{http_code}' -b $1.jar -X $2 -H "X-SennitFS: 1" -H "Content-Type: application/json" ${4:+-d "$4"} https://127.0.0.1:7980/api/$3; }
is "a user signs in to the web UI" "$(login tom '{"name":"tom","password":"looking at it"}')" 200
is "  not with another password" "$(login no '{"name":"tom","password":"looking at that"}')" 401
is "  sees the cluster" "$(api tom GET overview)" 200
is "  files of the user's bucket" "$(api tom GET 'buckets/readonly/files')" 200
is "  not of others" "$(api tom GET 'buckets/other/files')" 403
is "  and changes nothing" "$(api tom POST buckets '{"name":"toms","copies":1}')" 403
s user access tom --s3 readonly:ro --mount readonly:ro --ui read --control; s user token tom --out tom2.key 2>/dev/null; with tom2
fails_ "a new token ends the one before" ls /tom/readonly/d
is "one for control looks after the cluster" "$(/t/sennit bucket create --copies 1 toms --config tom2.toml && s bucket list | grep -c ^toms)" 1
s user delete tom; fails_ "without the user it is good for nothing" timeout 8 /t/sennit status --config tom2.toml
is "  nor is the password" "$(login no '{"name":"tom","password":"looking at it"}')" 401

# What a user may over S3 and with mounts are two things.
s user create --s3 mine,readonly:ro --mount other,mine:ro eve >eve.user
s user token eve --out eve.key 2>/dev/null; with eve; up /eve eve.toml
is "the mount shows what may be mounted" "$(ls /eve | tr '\n' ' ')" "mine other "
is "  S3 what may be used over S3" "$(at 7790 eve lsf S: | tr '\n' ' ')" "mine/ readonly/ "
is "one bucket is written over S3" "$(echo s3 | at 7790 eve rcat S:mine/eve && at 7790 ben cat S:mine/eve)" s3
fails_ "  and only read in the mount" sh -c 'echo x >/eve/mine/eve2 && sync -f /eve/mine'; is "    which it is" "$(cat /eve/mine/top)" top
is "one is only read over S3" "$(at 7790 eve cat S:readonly/top)" top
fails_ "  not written" at 7790 eve copyto big S:readonly/eve; has "    as they may not" "$out" "AccessDenied"
fails_ "  nor deleted from" at 7790 eve deletefile S:readonly/top; has "    as they may not" "$out" "AccessDenied"
fails_ "  and isn't in the mount" cat /eve/readonly/top
is "one is written in the mount" "$(echo m >/eve/other/eve && sync -f /eve/other && cat /all/other/eve)" m
fails_ "  and not read over S3" at 7790 eve cat S:other/top; has "    as they may not" "$out" 403
fails_ "  nor written" at 7790 eve copyto big S:other/eve2; has "    as they may not" "$out" 403
s user access eve --s3 other:ro --mount mine
fails_ "rights taken away count in the mount" cat /eve/other/top
given() { echo m2 >/eve/mine/eve3 && sync -f /eve/mine && [ "$(cat /all/mine/eve3)" = m2 ]; }
soon 3 "  new ones too" given
s3_out() { ! at 7790 eve cat S:mine/top; }
soon 35 "  and over S3" s3_out; is "    where the new one is read" "$(at 7790 eve cat S:other/top)" top

# Revoked.
s key revoke laptop
fails_ "a revoked mount gets nothing" ls /lim/mine/d
fails_ "  and can't be made again" timeout 5 /t/sennit status --config laptop.toml
/t/keys try dev/admin.toml laptop.toml other top >tried 2>&1 || true
has "  every request is refused" "$(tail -1 tried)" "are refused"
is "others go on" "$(cat /view/readonly/top)" top
s key revoke c4; is_down() { s status | grep -Eq "^c4 .* DOWN "; }
soon 30 "a revoked chunk server is out" is_down
echo after >/all/mine/after; sync -f /all; is "  and what is written goes elsewhere" "$(cat /all/mine/after)" after
is "revoked keys aren't listed" "$(s key list | grep -cE '^(laptop|c4) ')" 0

grep -h "level=ERROR\|panic" dev/*.log gate.log web.log | head -5
[ $fails = 0 ] && echo "all as it should be" || { grep -h "level=WARN" dev/*.log | tail -10; tail -n 3 mount-*.log; }
exit $fails
