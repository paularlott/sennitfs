#!/bin/sh
# sennit clone through a mount by root, ordinary users and in what containers
# are made of, in a privileged container of its own with a whole cluster.
#   test/clone.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-clone-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/clone.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 280 docker run --rm --privileged --memory 6g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/clone.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
like() { if echo "$2" | grep -Eq -- "$3"; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q rsync python3 util-linux setpriv coreutils procps findutils
cd /data; chmod 755 /data
/t/sennit dev --dir /data/dev >dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
mkdir /a; /t/sennit mount --config /data/dev/m1.toml --path demo /a 2>/data/mount.log & a=$!
for i in $(seq 100); do grep -q " /a fuse" /proc/mounts && break; sleep 0.1; done
clone() { /t/sennit clone "$@" 2>&1; }
as() { u=$1; shift; setpriv --reuid $u --regid $u --clear-groups "$@" 2>&1; } # without any capability
team() { setpriv --reuid 1000 --regid 1000 --groups 50 "$@" 2>&1; }

mkdir -p /a/s/open /a/s/shut /a/s/team; chmod 700 /a/s/shut
for i in $(seq 200); do echo $i >/a/s/open/$i; done
echo secret >/a/s/shut/x; echo secret >/a/s/secret; chmod 600 /a/s/secret
echo suid >/a/s/suid; chmod 4755 /a/s/suid; echo t >/a/s/team/t; chown 0:50 /a/s/team /a/s/team/t; chmod 2770 /a/s/team; chmod 640 /a/s/team/t
ln -s x /a/s/link; mkdir -m 1777 /a/tmp; mkdir -m 755 /a/roots

# Nobody has the cluster key here, nor its configuration.
like "root, no configuration" "$(clone /a/s /a/r1)" "^copied the folder as a whole"
like "  the same, one by one" "$(clone -v /a/s /a/r1v)" "copied 204 files .* 3 folders and 1 links"
is "  and that is the same" "$(rsync -acni --delete /a/r1/ /a/r1v/ 2>&1)" ""
is "  all is the same at once" "$(rsync -acni --delete /a/s/ /a/r1/ 2>&1)" ""
like "root gives it to others" "$(clone --chown 33:34 --exclude shut /a/s /a/r2)" "^copied 203"
is "  as rsync does" "$(rsync -acni --delete --chown 33:34 --exclude shut /a/s/ /a/r2/ 2>&1)" ""

out=$(as 1000 /t/sennit clone /a/s /a/tmp/u || echo "exit 1")
like "a user" "$out" "^copied 201 files .* 1 folders and 1 links"
like "  is told what wasn't" "$out" "not done: secret: permission denied"
like "  and it isn't a success" "$out" "^exit 1"
is "  has nothing of others" "$(find /a/tmp/u ! -user 1000 -o ! -group 1000 | wc -l)" 0
is "  nor what they can't read" "$(ls /a/tmp/u | tr '\n' ' ')" "link open suid "
is "  and no setuid" "$(stat -c %a /a/tmp/u/suid)" 755
is "  as rsync does" "$(as 1000 rsync -rlptcni --delete --exclude shut --exclude secret --exclude team --exclude suid /a/s/ /a/tmp/u/ | grep -v 'deleting\|^$')" ""
like "a user in the group" "$(team /t/sennit clone /a/s/team /a/tmp/g)" "^copied 1 files"
is "  keeps it" "$(stat -c %u:%g:%a /a/tmp/g /a/tmp/g/t | tr '\n' ' ')" "1000:50:2770 1000:50:640 "
like "a user can't give files away" "$(as 1000 /t/sennit clone --chown 0:0 /a/s/open /a/tmp/x)" "not allowed|only root"
is "  and nothing is left of it" "$(ls /a/tmp | tr '\n' ' ')" "g u "
like "a user can't make a folder there" "$(as 1000 /t/sennit clone /a/s/open /a/roots/x)" "permission denied"
like "nor put files there" "$(as 1000 /t/sennit clone /a/s/open /a/roots)" "permission denied"
like "nor delete them" "$(as 1000 /t/sennit clone --delete /a/tmp/g /a/s/open)" "permission denied"
like "nor copy what they can't enter" "$(as 1000 /t/sennit clone /a/s/shut /a/tmp/y)" "permission denied"
is "nothing changed" "$(ls -A /a/roots | wc -l) $(ls -A /a/s/open | wc -l)" "0 200"
chmod 700 /a/s; mkdir -m 777 /a/s/pub; echo 1 >/a/s/pub/1
like "nor below a folder they can't go through" "$(as 1000 /t/sennit clone /a/s/pub /a/tmp/z)" "permission denied"
chmod 755 /a/s; rm -r /a/s/pub
like "a dry run" "$(as 1000 /t/sennit clone -n /a/s /a/tmp/new/er)" "^would have copied 201 files"
is "  makes nothing" "$(ls /a/tmp | tr '\n' ' ')" "g u "

# What was set just before counts.
mkdir /a/now; stale=0
for i in $(seq 20); do
	echo $i >/a/now/f; chmod 600 /a/now/f; clone /a/now /a/roots/n >/dev/null
	chown 1000 /a/now/f; as 1000 /t/sennit clone /a/now /a/tmp/n$i >/dev/null || stale=$((stale + 1))
	chown 0 /a/now/f; as 1000 /t/sennit clone --all /a/now /a/tmp/n$i >/dev/null && stale=$((stale + 1))
	rm /a/now/f
done
is "an owner and mode set just before count" $stale 0
exec 5>/a/now/open; echo part >&5; clone /a/now /a/r5 >/dev/null; exec 5>&-
is "and what a program has written so far" "$(cat /a/r5/open)" part

# As in containers: root there without the capabilities, a user namespace, a
# folder that is mounted read-only, and one that is all they have.
nocap="setpriv --bounding-set=-all --inh-caps=-all"
like "root without capabilities is an ordinary user" "$($nocap /t/sennit clone --chown 33:33 /a/s /a/tmp/x 2>&1)" "not allowed"
chown 7:7 /a/s/secret
like "  who can't read all" "$($nocap /t/sennit clone /a/s /a/roots/nocap 2>&1)" "not done: secret: permission denied"
like "root of a user namespace can't either" "$(unshare --user --map-root-user --setgroups=deny /t/sennit clone /a/s /a/roots/ns 2>&1)" "secret: permission denied|ermission denied|not permitted"
is "  didn't get it" "$(ls /a/roots/*/secret 2>/dev/null | wc -l)" 0
mkdir /data/ro /data/only; mount --bind /a/roots /data/ro; mount -o remount,ro,bind /data/ro; mount --bind /a/s/open /data/only
like "not into what is mounted read-only" "$(clone /a/s/open /data/ro)" "read-only"
like "nor a new folder there" "$(clone /a/s/open /data/ro/new)" "read-only"
like "but from it" "$(clone /data/ro /a/tmp/fromro)" "^copied"
like "a folder mounted by itself" "$(clone /data/only /a/r3)" "^copied the folder as a whole"
is "  all of it" "$(rsync -acni --delete /data/only/ /a/r3/ 2>&1)" ""
like "a folder elsewhere" "$(clone /a/s /data/x)" "isn't under a SennitFS mount"
like "into itself" "$(clone /a/s /a/s/open/x)" "in the other"
is "  and nothing is left of that" "$(ls -A /a/s/open | wc -l)" 200

# A container that has a folder, but not all below: one is hidden from it, one is
# read-only. Neither the key nor being root there helps.
mkdir -p /a/app/conf /a/app/masked /a/app/code /a/up/conf /data/app /data/empty
echo hidden >/a/app/masked/m; echo old >/a/app/conf/c; echo code >/a/app/code/c; echo new >/a/up/conf/c; chmod -R a+rwX /a/app /a/up
mount --bind /a/app /data/app; mount --bind /a/app/conf /data/app/conf; mount -o remount,ro,bind /data/app/conf; mount --bind /data/empty /data/app/masked
for who in "as 1000" "env"; do
	like "what is hidden stays that ($who)" "$($who /t/sennit clone /data/app /a/tmp/leak 2>&1)" "mounted at (conf|masked) "
	like "what is read-only as well ($who)" "$($who /t/sennit clone --all /a/up /data/app 2>&1)" "mounted at (conf|masked) "
	like "also with --delete ($who)" "$($who /t/sennit clone --delete /a/now /data/app 2>&1)" "mounted at (conf|masked) "
done
is "  nothing was got or changed" "$(cat /a/tmp/leak/masked/m 2>/dev/null; cat /a/app/conf/c)" old
like "one left out doesn't matter" "$(clone --exclude /conf --exclude masked /data/app /a/r6)" "^copied 1 files"
like "one that is only elsewhere neither" "$(clone /data/app/code /a/r7)" "^copied the folder as a whole"
is "  all of it" "$(rsync -acni --delete /data/app/code/ /a/r7/ 2>&1)" ""

# The mount doesn't trust whoever asks to be this command.
cat >/data/ask.py <<'EOF'
import errno, fcntl, json, os, struct, sys
SIZE = 16376
def op(n): return 3 << 30 | SIZE << 16 | ord('S') << 8 | n
def ask(fd, n, data=b""):
    b = bytearray(data.ljust(SIZE, b"\0"))
    try:
        fcntl.ioctl(fd, op(n), b, True)
    except OSError as e:
        return errno.errorcode[e.errno]
    return bytes(b)
def start(fd, **r):
    q = json.dumps(r).encode()
    return ask(fd, 0xc2, struct.pack("<II", len(q), 0) + q)
def say(what, r): print(what, r if isinstance(r, str) else "allowed")
src = os.open("/a/s/open", os.O_RDONLY)
other = os.open("/a/roots/log", os.O_RDWR) # which they may write, in a folder they may not
say("a file they didn't make", ask(other, 0xc1))
word = ask(os.open("/a/roots", os.O_RDONLY), 0xc1)[:26].decode()
say("a folder only opened", start(src, Target=word))
say("no such word", start(src, Target="x"))
say("nothing began", ask(src, 0xc3))
say("a wrong length", ask(src, 0xc2, struct.pack("<II", 1 << 31, 0)))
say("not ours", ask(src, 0xc9))
f = os.open("/a/tmp/mine", os.O_RDWR | os.O_CREAT | os.O_EXCL)
word = ask(f, 0xc1)[:26].decode()
say("names to be made", start(src, Target=word, Names=["../roots"]))
word = ask(f, 0xc1)[:26].decode()
say("another's owner", start(src, Target=word, UID=0))
word = ask(f, 0xc1)[:26].decode()
f = os.open("/a/tmp/mine2", os.O_RDWR | os.O_CREAT | os.O_EXCL)
print("of others' answers", sum(any(ask(f, 0xc1)[26:]) for _ in range(80)))
print("word", word) if len(sys.argv) > 1 else None
EOF
# Nor can it be kept from the mount, by asking from where those aren't seen.
cat >/data/root.py <<'EOF'
import sys
exec(open("/data/ask.py").read().split("src = ")[0])
src = os.open("/data/app", os.O_RDONLY)
os.makedirs("/a/tmp/leak2", exist_ok=True); os.chmod("/a/tmp/leak2", 0o777)
f = os.open("/a/tmp/leak2/.t", os.O_RDWR | os.O_CREAT | os.O_EXCL)
os.chroot(sys.argv[1]); os.chdir("/"); os.setgroups([]); os.setgid(1000); os.setuid(1000)
print(start(src, Target=ask(f, 0xc1)[:26].decode()))
import time; time.sleep(1); print(ask(src, 0xc3)[:300].strip(b"\0")[8:])
EOF
chmod 777 /a/tmp; mkdir -p /data/other /data/room; mount -t tmpfs none /data/other; mkdir /data/room/x; mount --bind /a/app/code /data/room/x
for r in /data/other /data/app/code /data/room; do
	python3 /data/root.py $r >/data/rootout 2>&1 || true
	is "asking from $r" "$(cat /a/tmp/leak2/masked/m 2>&1 | grep -c hidden)" 0
	like "  is refused" "$(cat /data/rootout)" "mounted"; rm -rf /a/tmp/leak2
done
umount /data/other /data/room/x
umount /data/app/masked /data/app/conf /data/app
echo >/a/roots/log; chmod 666 /a/roots/log
out=$(as 1000 python3 /data/ask.py word)
is "by hand: only what is allowed" "$(echo "$out" | grep -v ^word)" "a file they didn't make EINVAL
a folder only opened EPERM
no such word EPERM
nothing began EINVAL
a wrong length EINVAL
not ours ENOTTY
names to be made EPERM
another's owner EPERM
of others' answers 0"
word=$(echo "$out" | sed -n 's/^word //p')
is "another's word is no use" "$(as 1001 python3 -c "
import sys; sys.argv=['x']
src=open('/data/ask.py').read().split('src = ')[0]; exec(src)
say('word', start(os.open('/a/s/open', os.O_RDONLY), Target='$word'))")" "word EPERM"

# Nobody can hold it up by not reading, nor take all room.
mkdir /a/big; for d in $(seq 300); do mkdir /a/big/$d; for f in $(seq 60); do echo $d $f >/a/big/$d/$f; done; done
cat >/data/idle.py <<'EOF'
import sys, time
exec(open("/data/ask.py").read().split("src = ")[0])
keep = []
for n in range(10):
    src = os.open("/a/big", os.O_RDONLY)
    os.mkdir(f"/a/tmp/idle{n}")
    f = os.open(f"/a/tmp/idle{n}/.t", os.O_RDWR | os.O_CREAT | os.O_EXCL)
    word = ask(f, 0xc1)[:26].decode()
    keep.append((src, f, start(src, Target=word, Tell=True)))
print(*[k[2] if isinstance(k[2], str) else "began" for k in keep], flush=True)
time.sleep(60)
EOF
as 1000 python3 /data/idle.py >/data/idle & idle=$!
for i in $(seq 50); do [ -s /data/idle ] && break; sleep 0.1; done
is "a user can have only so many" "$(cat /data/idle)" "began began began began began began began began EAGAIN EAGAIN"
s=$(date +%s); clone /a/now /a/r8 >/dev/null; is "root doesn't wait for them" "$(($(date +%s) - s < 3))" 1
for i in $(seq 100); do [ $(find /a/tmp/idle7 -type f | wc -l) = 18001 ] && break; sleep 0.2; done
is "they end though nobody reads" "$(find /a/tmp/idle7 -type f | wc -l)" 18001
pkill -f idle.py; wait $idle 2>/dev/null || true
as 1000 python3 - <<'EOF'
import os
os.mkdir("/a/tmp/deep"); os.chdir("/a/tmp/deep")
for i in range(1500):
    os.mkdir("d" * 250); os.chdir("d" * 250)
EOF
mkdir -m 777 /a/none
like "a very deep folder isn't followed all the way" "$(as 1000 /t/sennit clone --delete /a/none /a/tmp/deep | cut -c1-300)" "path is too long"
like "  nor copied" "$(as 1000 /t/sennit clone /a/tmp/deep /a/tmp/deep2 | cut -c1-300)" "path is too long"
echo "note the mount's most memory: $(awk '/VmHWM/ {print int($2 / 1024)}' /proc/$a/status) MB"

# Many at once, and one that is killed.
pids=; for i in 1 2 3 4 5 6; do clone /a/big /a/tmp/many$i >/data/many$i & pids="$pids $!"; done
for p in $pids; do wait $p || { echo "FAIL a clone of many"; cat /data/many*; fails=1; break; }; done
is "six at once" "$(cat /data/many* | grep -c "^copied the folder as a whole")" 6
is "  are right" "$(for i in 1 2 3 4 5 6; do rsync -acni --delete /a/big/ /a/tmp/many$i/ 2>&1 | head -3; done)" ""
/t/sennit clone -v /a/big /a/tmp/cut >/dev/null 2>&1 & p=$!; sleep 0.15; kill -9 $p; wait $p 2>/dev/null || true
sleep 1; n=$(find /a/tmp/cut -type f | wc -l); sleep 1; m=$(find /a/tmp/cut -type f | wc -l)
echo "note killed after $n files"
is "a killed one stops" "$n" "$m"
clone /a/big /a/tmp/cut >/dev/null
is "  and goes on when run again" "$(rsync -acni --delete /a/big/ /a/tmp/cut/ 2>&1 | head -3)" ""
is "no file was left over" "$(find /a -name '.sennit-clone-*' | wc -l)" 0
umount /data/ro /data/only; umount /a; wait $a || { echo "FAIL the mount ended badly"; fails=1; }
kill -INT $dev; wait $dev || true
[ $fails = 0 ] || { tail -20 /data/mount.log | cut -c1-300; exit 1; }
