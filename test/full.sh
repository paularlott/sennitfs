#!/bin/sh
# What happens when disks are full, with a real cluster in a container of its
# own. Each chunk server and each master has a small disk: a file behind a loop
# device, with an ext4 of its own. They are filled through a mount, with synced
# writes and over S3, and by something else than SennitFS. What was acknowledged
# has to be there, nothing may hang, and deleting has to give room back.
#   test/full.sh [SENNIT]    another Linux binary, to compare
# PARTS="chunks one other small masters db cache" runs only some of it.
# PARTS=times takes one and a half hours: how long deleting takes to give room
# back with the times that are set by default.
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-full-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	if [ -n "${1:-}" ]; then cp "$1" "$tmp/sennit"; else
		CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -trimpath -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/full.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	timeout 9000 docker run --rm --privileged --memory 8g --cpus 6 --name $name -e PARTS -v "$tmp:/t:ro" -v /data alpine:latest sh /t/full.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
# has WHAT TEXT PATTERN: a pattern as for case
has() { case "$2" in $3) echo "ok $1";; *) echo "FAIL $1: got '$2', want '$3'"; fails=1;; esac; }
apk add -q e2fsprogs losetup mount umount python3 coreutils procps curl
mkdir -p /data/img; cd /data

# ---- disks

# disk NAME MB: an ext4 of its own at /d/NAME. The loop device is let go of at once,
# so it is gone with the mount, also if this is killed.
disk() {
	truncate -s $2M img/$1; mkfs.ext4 -q -m 0 img/$1; mkdir -p /d/$1
	for k in $(seq 20); do
		dev=$(losetup -f); dev=${dev%% *}; [ -b $dev ] || mknod $dev b 7 ${dev#/dev/loop}
		losetup $dev img/$1 2>/dev/null && break; dev=; sleep 0.2
	done
	mount -t ext4 -o noatime $dev /d/$1; losetup -d $dev
}
clean() {
	set +e; cd /
	pkill -9 python3; pkill -9 sennit
	for m in $(awk '$3 ~ /fuse/ && $2 ~ "^/(a|b)$" {print $2}' /proc/mounts); do umount -l $m; done
	sleep 0.5
	for m in $(awk '$2 ~ "^/d/" {print $2}' /proc/mounts); do umount $m || umount -l $m; done
	rm -rf /d /data/img /data/n; mkdir -p /data/img; cd /data; set -e
}
trap 'r=$?; clean >/dev/null 2>&1; exit $r' EXIT
trap 'exit 1' INT TERM
free() { df -m --output=avail /d/$1 | tail -1 | tr -d ' '; }
# eat NAME MB: something else than SennitFS takes all but so much of a disk
eat() { n=$(($(free $1) - $2)); [ $n -le 0 ] || dd if=/dev/zero of=/d/$1/other bs=1M count=$n status=none 2>/dev/null || true; [ $2 -gt 0 ] || cat /dev/zero >/d/$1/other2 2>/dev/null || true; }
spit() { rm -f /d/$1/other /d/$1/other2; }

# ---- the cluster

run() { /t/sennit run --config /data/n/$1.toml >>/data/n/$1.log 2>&1 & eval "pid_$1=$!"; }
# One that is ending is hidden from pgrep a moment before it has given its files and
# its lock back, so that is waited for as well.
stop() { pkill ${2:--TERM} -f "run --config /data/n/$1.toml" || true; for k in $(seq 300); do pgrep -f "run --config /data/n/$1.toml" >/dev/null || { eval "wait \$pid_$1" 2>/dev/null || true; return 0; }; sleep 0.1; done; echo "FAIL $1 doesn't stop"; fails=1; pkill -9 -f "run --config /data/n/$1.toml"; sleep 0.5; }
alive() { pgrep -f "run --config /data/n/$1.toml" >/dev/null; }
s() { timeout 60 /t/sennit "$@" --config /data/n/c1.toml; }
active() { s status 2>/dev/null | awk '$3 ~ /^active/ {print $1}'; }
MASTERS='"m1=127.0.0.1:7010", "m2=127.0.0.1:7020", "m3=127.0.0.1:7030"'
master() { # NAME PORT
	cat >n/$1.toml <<-T
	name = "$1"
	cluster_key_file = "key"
	masters = [$MASTERS]
	data = "/d/$1/data"
	listen = "127.0.0.1:$2"
	[master]
	down_wait = "10s"
	balance_mbps = 200
	repair_mbps = 200
	T
	[ -n "${TIMES:-}" ] || cat >>n/$1.toml <<-T
	scan_every = "5s"
	delete_wait = "8s"
	unused_time = "8s"
	removed_time = "8s"
	T
}
chunks() { # NAME PORT
	cat >n/$1.toml <<-T
	name = "$1"
	cluster_key_file = "key"
	masters = [$MASTERS]
	data = "$1"
	listen = "127.0.0.1:$2"
	[chunks]
	disks = ["/d/$1/chunks"]
	T
}
up() { [ -n "$(active)" ] && [ "$(s status | grep -c " up ")" = $1 ]; }
# until SECONDS WHAT COMMAND...: and says how long it took
until_ok() {
	n=$1 what=$2; shift 2; t0=$(date +%s)
	while [ $(($(date +%s) - t0)) -lt $n ]; do "$@" >/dev/null 2>&1 && { echo "ok $what (after $(($(date +%s) - t0)) s)"; return 0; }; sleep 0.5; done
	echo "FAIL $what: not in $n s"; fails=1; why
}
why() { s status 2>&1 | head -40; for l in n/*.log; do echo "--- $l"; grep -E 'WARN|ERROR|panic' $l | cut -c1-300 | uniq -c -f 3 | tail -6; done; }
# cluster MB...: three masters with 700 MB each, and a chunk server for each size
cluster() {
	clean >/dev/null 2>&1; mkdir -p n; rm -f sums; /t/sennit key cluster >n/key
	for i in 1 2 3; do disk m$i 700; master m$i 70${i}0; run m$i; done
	i=0; for mb in "$@"; do i=$((i + 1)); disk c$i $mb; chunks c$i 71${i}0; run c$i; done
	until_ok 60 "a cluster with chunk disks of $* MB" up $#
	s bucket create --copies 2 bkt
	mounted a
}
mounted() { d=$1; shift; mkdir -p /$d; /t/sennit mount --config /data/n/c1.toml "$@" /$d 2>>n/mount-$d.log & for k in $(seq 200); do grep -q " /$d fuse" /proc/mounts && return 0; sleep 0.1; done; echo "FAIL no mount"; fails=1; }
unmounted() { timeout 20 umount /$1 2>/dev/null || { pkill -9 -f "sennit mount.* /$1\$" || true; umount -l /$1 || true; }; for k in $(seq 100); do pgrep -f "sennit mount.* /$1\$" >/dev/null || return 0; sleep 0.1; done; pkill -9 -f "sennit mount.* /$1\$" || true; }

# What is acknowledged is noted in "sums", with its checksum.
cat >w.py <<'P'
import errno, hashlib, os, random, select, signal, sys, time
# What hangs in the kernel can't be interrupted but by killing it, so another
# process does the work.
class Hangs(Exception): pass
def within(limit, fn, *a):
    r, w = os.pipe(); pid = os.fork()
    if pid == 0:
        os.close(r)
        try: fn(*a); os.write(w, b"0")
        except OSError as e: os.write(w, str(e.errno).encode())
        os._exit(0)
    os.close(w)
    if not select.select([r], [], [], limit)[0]:
        os.kill(pid, signal.SIGKILL); os.close(r); raise Hangs()
    n = int(os.read(r, 20) or errno.EPIPE); os.close(r); os.waitpid(pid, 0)
    if n: raise OSError(n, os.strerror(n))
def put(path, b, final=None):
    fd = os.open(path, os.O_CREAT | os.O_TRUNC | os.O_WRONLY, 0o644)
    try:
        for at in range(0, len(b), 1 << 20): os.write(fd, b[at:at + (1 << 20)])
        os.fsync(fd)
    finally: os.close(fd)
    if final: os.rename(path, final)
def note(path, b):
    with open("/data/sums", "a") as f: print(path, hashlib.sha256(b).hexdigest(), file=f)
def same(path, want):
    if hashlib.sha256(open(path, "rb").read()).hexdigest() != want: raise OSError(errno.EBADMSG, "other")
def name(e): return "HANGS" if isinstance(e, Hangs) else errno.errorcode.get(e.errno, str(e))
what, a = sys.argv[1], sys.argv[2:]
if what == "fill": # FOLDER PREFIX BYTES MOST LIMIT: until one fails. Says how, how soon, and how many went well.
    n, longest = 0, 0
    os.makedirs(a[0], exist_ok=True)
    while n < int(a[3]):
        b = os.urandom(int(a[2])); p = f"{a[0]}/{a[1]}{n}"; t = time.time()
        try: within(int(a[4]), put, p, b)
        except (OSError, Hangs) as e:
            print(name(e), "%.0f" % (time.time() - t), n, "longest %.1f" % longest); sys.exit()
        longest = max(longest, time.time() - t); note(p, b); n += 1
    print("none", 0, n, "longest %.1f" % longest)
elif what == "one": # PATH BYTES LIMIT: written under another name and renamed, and noted if that went well
    b = os.urandom(int(a[1]))
    try: within(int(a[2]), put, a[0] + ".new", b, a[0]); note(a[0], b); print("ok")
    except (OSError, Hangs) as e: print(name(e))
elif what == "check": # FOLDER: what is noted, as it is there. The last note of a file counts.
    bad = 0; l = dict(x.split() for x in open("/data/sums"))
    for p, want in l.items():
        if bad > 20: break
        try: within(40, same, p.replace("/a/", a[0] + "/", 1), want)
        except (OSError, Hangs) as e: bad += 1; print(p, name(e), file=sys.stderr)
    print(bad, "bad"); print(len(l), "files", file=sys.stderr)
elif what == "forget": # PATH...: those deleted
    l = [x for x in open("/data/sums") if x.split()[0] not in a]
    open("/data/sums", "w").writelines(l)
P
checked() { # WHAT: all that was acknowledged, read by a new mount
	mounted b; is "$1" "$(python3 w.py check /b 2>check.err)" "0 bad"; tail -1 check.err | sed 's/^/note /'; [ $(wc -l <check.err) = 1 ] || head -5 check.err; unmounted b
}
delete() { for f in "$@"; do timeout 60 rm $f || { echo "FAIL $f can't be deleted"; fails=1; }; done; python3 w.py forget "$@"; }
writes() { [ "$(python3 w.py one $1 ${2:-4000000} 20)" = ok ]; }
part() { case " ${PARTS:-chunks one other small masters db cache} " in *" $1 "*) echo "== $2"; t1=$(date +%s);; *) return 1;; esac; }

if part chunks "all chunk disks fill up"; then
	cluster 1200 1200 1200
	echo 0123456789abcdef0123456789abcdef >n/secret; s user create --s3 bkt --mount bkt --secret-file n/secret u >/dev/null; key=$(s user list | awk '$1 == "u" {print $2}')
	cat >n/s3.toml <<-T
	name = "s3"
	cluster_key_file = "key"
	masters = [$MASTERS]
	data = "s3"
	listen = "127.0.0.1:7210"
	[s3]
	listen = "127.0.0.1:7290"
	T
	run s3
	s3() { timeout 90 curl -s -m 80 --aws-sigv4 aws:amz:us-east-1:s3 --user "$key:$(cat n/secret)" "$@"; }
	head -c 4000000 /dev/urandom >obj; until_ok 20 "S3 answers" curl -s http://127.0.0.1:7290/
	is "an object is stored" "$(s3 -o /dev/null -w '%{http_code}' -T obj http://127.0.0.1:7290/bkt/obj0)" 200
	python3 w.py one /a/bkt/old 20000000 60 >/dev/null
	r=$(python3 w.py fill /a/bkt/f big 20000000 1000 90); echo "note $r"
	has "a synced write says that there is no room" "$r" "ENOSPC *"
	r=$(python3 w.py fill /a/bkt/f small 100000 20000 90); echo "note $r"
	has "so does a small one" "$r" "ENOSPC *"
	is "replacing a file fails as well" "$(python3 w.py one /a/bkt/old 20000000 90)" ENOSPC
	head -c 4000000 /dev/urandom >obj1 # the same content again would need no room
	t0=$(date +%s); r=$(s3 -w ' %{http_code}' -T obj1 http://127.0.0.1:7290/bkt/obj1 | tr '\n' ' '); echo "note S3 after $(($(date +%s) - t0)) s: $r"
	has "S3 says so" "$r" "*InsufficientStorage*507"
	is "a new object that failed isn't there" "$(s3 -o /dev/null -w '%{http_code}' http://127.0.0.1:7290/bkt/obj1)" 404
	is "one stored before is" "$(s3 http://127.0.0.1:7290/bkt/obj0 | cmp - obj && echo same)" same
	is "names can still be made" "$(timeout 20 mkdir /a/bkt/dir && echo ok)" ok
	r=$(df --output=avail -m /a/bkt | tail -1 | tr -d ' ')
	is "df says that it is full" "$([ "$r" -lt 100 ] && echo yes || echo "$r")" yes
	s status >st; grep -i "full" st || true
	is "status says so" "$(grep -c '^FULL' st)" 1
	sleep 2; : >keep; (cp /a/bkt/f/big0 /a/bkt/copy && echo done || echo failed) >cp.out 2>&1 & cpid=$!
	sleep 30; if kill -0 $cpid 2>/dev/null; then echo "FAIL cp hangs"; fails=1; kill -9 $cpid; else echo "note cp says: $(cat cp.out | tr '\n' ' ')"; echo "ok cp doesn't hang"; fi
	for i in 1 2 3; do alive c$i && r=yes || r=no; is "c$i runs" $r yes; done
	stop c2 -KILL; run c2; stop $(active) -KILL; for i in 1 2 3; do alive m$i || run m$i; done
	until_ok 60 "all start again after kill -9 of a chunk server and the active master" up 3
	checked "all that was acknowledged is there"
	is "it is still full" "$(python3 w.py one /a/bkt/still 20000000 90)" ENOSPC
	delete $(ls -d /a/bkt/f/big* | head -20); t0=$(date +%s)
	until_ok 240 "20 files deleted, and writing works again" writes /a/bkt/again
	r=$(python3 w.py fill /a/bkt/g more 20000000 14 90); echo "note $r"; has "most of that room can be used" "$r" "none *"
	delete $(ls -d /a/bkt/f/* /a/bkt/g/*)
	until_ok 240 "all deleted, and there is room for as much as before" sh -c "[ \$(df --output=avail -m /a/bkt | tail -1) -gt 1300 ]"
	r=$(python3 w.py fill /a/bkt/h anew 20000000 60 90); echo "note $r"; has "1.2 GB are written again" "$r" "none *"
	checked "all is right"
	echo "note took $(($(date +%s) - t1)) s"
fi

if part one "one chunk disk after another is full"; then
	cluster 1200 1200 1200 1200
	eat c1 100
	r=$(python3 w.py fill /a/bkt/f big 20000000 15 90); echo "note $r"; has "with one nearly full, writing goes on" "$r" "none *"
	eat c1 0; sleep 1
	r=$(python3 w.py fill /a/bkt/f2 big 20000000 10 90); echo "note $r"; has "with one full to the last byte too" "$r" "none *"
	eat c2 0; sleep 1
	r=$(python3 w.py fill /a/bkt/f3 big 20000000 10 90); echo "note $r"; has "with two" "$r" "none *"
	eat c3 0; sleep 1
	r=$(python3 w.py one /a/bkt/x 20000000 90); is "with three there is no room for two copies" "$r" ENOSPC
	stop c1 -KILL; run c1; until_ok 40 "one whose disk is full to the last byte starts" up 4
	checked "all that was acknowledged is there"
	for i in 1 2 3; do spit c$i; done
	until_ok 60 "once there is room writing goes on by itself" writes /a/bkt/y 20000000
	for i in 1 2 3 4; do alive c$i && r=yes || r=no; is "c$i ran all along" $r yes; done
	echo "note took $(($(date +%s) - t1)) s"
fi

if part other "something else fills all chunk disks to the last byte"; then
	cluster 1200 1200 1200
	r=$(python3 w.py fill /a/bkt/f big 20000000 20 90); echo "note $r"
	python3 w.py fill /a/bkt/busy s 50000 100000 60 >busy.out & busy=$!
	sleep 3; for i in 1 2 3; do eat c$i 0; done
	wait $busy; cat busy.out; has "who writes meanwhile is told" "$(cat busy.out)" "ENOSPC *"
	rm -f /a/bkt/f/big1; python3 w.py forget /a/bkt/f/big1
	sleep 75 # chunks are deleted, and packs looked at
	for i in 1 2 3; do alive c$i && r=yes || r=no; is "c$i still runs" $r yes; done
	checked "all that was acknowledged is there"
	stop c1 -KILL; run c1; stop c2; run c2
	until_ok 40 "chunk servers start with full disks" up 3
	checked "and it is there after that"
	for i in 1 2 3; do spit c$i; done
	until_ok 60 "once there is room writing goes on by itself" writes /a/bkt/y 20000000
	stop c3 -KILL; run c3; until_ok 40 "c3 starts" up 3
	checked "all is right"
	echo "note took $(($(date +%s) - t1)) s"
fi

if part small "a small disk beside large ones, and draining without room"; then
	cluster 300 1500 1500
	r=$(python3 w.py fill /a/bkt/f big 20000000 1000 90); echo "note $r"
	has "it is full only when the large ones are" "$r" "ENOSPC *"; n=$(echo $r | cut -d' ' -f3)
	[ $n -ge 60 ] && r=yes || r="$n files"; is "and most of the room is used" "$r" yes
	checked "all that was acknowledged is there"
	s server drain c1 --yes
	sleep 20; s status | grep -E "^(draining|NO ROOM|FULL)" | sed 's/^/note /'
	has "status says that draining waits for room" "$(s status | grep '^draining c1')" "*no room*"
	delete $(ls -d /a/bkt/f/big* | head -$((n / 3)))
	until_ok 240 "with room it is drained" sh -c "/t/sennit status --config /data/n/c1.toml | grep -q '^draining c1.*can be taken away'"
	stop c1 -KILL; until_ok 30 "it can be forgotten" s server forget c1
	# A server is lost, and there is no room for its copies.
	disk c4 1500; chunks c4 7140; run c4; until_ok 30 "another one is added" up 3
	python3 w.py fill /a/bkt/g big 20000000 1000 90 | sed 's/^/note /'
	stop c4 -KILL; sleep 30
	has "status says that repair waits for room" "$(s status | grep '^NO ROOM')" "NO ROOM*"
	checked "all is there with one copy each"
	run c4; until_ok 90 "the lost one is back" sh -c "/t/sennit status --config /data/n/c1.toml | awk '/^too few copies/ {exit \$NF != 0}'"
	checked "all is right"
	echo "note took $(($(date +%s) - t1)) s"
fi

if part masters "masters' disks are full"; then
	cluster 1500 1500 1500
	r=$(python3 w.py fill /a/bkt/f x 50000 300 60); echo "note $r"
	for full in 100 0; do
		echo "note masters' disks with $full MB left"
		a=$(active); eat $a $full; sleep 4
		until_ok 40 "with the active one full writing goes on" writes /a/bkt/one$full
		r=$(python3 w.py fill /a/bkt/f$full x 50000 100 60); echo "note $r"; has "and goes on going on" "$r" "none *"
		is "status says which is full" "$(s status | grep -ci "^$a .*disk full")" 1
		b=m1; [ $a = m1 ] && b=m2; eat $b $full; sleep 4
		r=$(python3 w.py one /a/bkt/two$full 50000 60); is "with two full it says that there is no room" "$r" ENOSPC
		is "reading goes on" "$(timeout 30 cat /a/bkt/f/x7 | sha256sum | cut -d' ' -f1)" "$(awk '$1 == "/a/bkt/f/x7" {print $2}' sums)"
		for i in 1 2 3; do eat m$i $full; done; sleep 4
		r=$(python3 w.py one /a/bkt/three$full 50000 60); is "with all full too" "$r" ENOSPC
		for i in 1 2 3; do alive m$i && r=yes || r=no; is "m$i runs" $r yes; done
		stop $(active) -KILL; for i in 1 2 3; do alive m$i || run m$i; done; sleep 5
		for i in 1 2 3; do alive m$i && r=yes || r=no; is "m$i runs after the active one was killed" $r yes; [ $r = yes ] || tail -n 5 n/m$i.log; done
		for i in 1 2 3; do spit m$i; done
		until_ok 60 "with room writing goes on by itself" writes /a/bkt/four$full
		checked "all that was acknowledged is there"
	done
	# All at once while files are written, and all are killed.
	python3 w.py fill /a/bkt/busy s 20000 100000 60 >busy.out & busy=$!
	sleep 2; for i in 1 2 3; do eat m$i 0 & done; wait $busy; has "who writes meanwhile is told" "$(cat busy.out)" "ENOSPC *"
	for i in 1 2 3; do stop m$i -KILL; done; for i in 1 2 3; do run m$i; done; sleep 8; for i in 1 2 3; do alive m$i || { echo "note m$i didn't start"; tail -n 3 n/m$i.log; }; done
	for i in 1 2 3; do spit m$i; done; sleep 1; for i in 1 2 3; do alive m$i || run m$i; done
	until_ok 60 "all killed while full, and with room they go on" writes /a/bkt/five
	checked "all that was acknowledged is there"
	# They are asked one after another, so one more entry meanwhile isn't a difference.
	same() { s status >st; [ "$(awk '$1 ~ /^m[123]$/ {print $6}' st | sort -u | wc -l)" = 1 ] && [ "$(grep -c '^m[123] ' st)" = 3 ]; }
	until_ok 20 "all masters are at the same entry" same
	echo "note took $(($(date +%s) - t1)) s"
fi

if part db "databases while it gets full"; then
	cluster 700 700 700
	cat >lite.py <<'P'
import sqlite3, sys, time
c = sqlite3.connect(sys.argv[1], isolation_level=None, timeout=60)
c.execute("pragma journal_mode=" + sys.argv[2]); c.execute("pragma synchronous=full")
c.execute("create table if not exists t(id integer primary key, v text)")
n = c.execute("select coalesce(max(id), 0) from t").fetchone()[0]
end = time.time() + float(sys.argv[3])
while time.time() < end:
    try: c.execute("insert into t values(?, ?)", (n + 1, "x" * 2000)); n += 1; print(n, flush=True)
    except sqlite3.Error as e: print(e, file=sys.stderr, flush=True); time.sleep(1)
P
	for m in wal delete; do python3 lite.py /a/bkt/$m.db $m 600 >$m.out 2>$m.err & done
	sleep 5; python3 w.py fill /a/bkt/f big 5000000 1000 90 | sed 's/^/note /'
	sleep 40; for i in 1 2 3; do [ $i = 3 ] || eat c$i 0; done; sleep 20
	for m in wal delete; do echo "note $m: $(tail -1 $m.out) rows, $(wc -l <$m.err) errors: $(sort $m.err | uniq -c | sort -rn | head -2 | tr '\n' ' ')"; done
	for m in wal delete; do n=$(tail -1 $m.out); eval "n$m=$n"; done
	stop c2 -KILL; run c2; stop $(active) -KILL; for i in 1 2 3; do alive m$i || run m$i; done; until_ok 40 "a chunk server and the active master killed" up 3
	for i in 1 2; do spit c$i; done; delete $(ls -d /a/bkt/f/big* | head -60)
	for m in wal delete; do eval "n=\$n$m"; until_ok 200 "$m: rows are added again" sh -c "[ \$(tail -1 $m.out) -gt $((n + 5)) ]"; done
	pkill -f lite.py; sleep 1; unmounted a; mounted a
	for m in wal delete; do
		r=$(timeout 90 python3 -c 'import sqlite3,sys;c=sqlite3.connect(sys.argv[1],timeout=60);print(c.execute("pragma integrity_check").fetchone()[0],c.execute("select count(*)>=%s and count(*)=max(id) from t"%sys.argv[2]).fetchone()[0])' /a/bkt/$m.db $(tail -1 $m.out) 2>&1 | tail -1)
		is "$m: the database is sound and has every row" "$r" "ok 1"
	done
	checked "all that was acknowledged is there"
	echo "note took $(($(date +%s) - t1)) s"
fi

if part cache "a mount's disk cache on a full disk"; then
	cluster 1200 1200 1200
	disk c9 200; unmounted a; mounted a --disk-cache /d/c9/cache=1GB
	r=$(python3 w.py fill /a/bkt/f big 20000000 20 60); echo "note $r"; has "writing goes on" "$r" "none *"
	is "and reading" "$(python3 w.py check /a 2>/dev/null)" "0 bad"
	eat c9 0; is "and with not a byte left" "$(python3 w.py check /a 2>/dev/null)" "0 bad"
	r=$(python3 w.py fill /a/bkt/g big 20000000 5 60); has "writing too" "$r" "none *"
	unmounted a; mounted a --disk-cache /d/c9/cache=1GB; is "a mount starts with it" "$(python3 w.py check /a 2>/dev/null)" "0 bad"
	echo "note took $(($(date +%s) - t1)) s"
fi
if [ "${PARTS:-}" = times ]; then
	TIMES=default; part times "how long it takes with the times set by default"
	cluster 1200 1200 1200
	python3 w.py one /a/bkt/changed 300000000 60 >/dev/null
	r=$(python3 w.py fill /a/bkt/f big 20000000 1000 90); echo "note $r"; has "it is full" "$r" "ENOSPC *"
	t2=$(date +%s); python3 w.py forget /a/bkt/changed
	is "a file of 300 MB can be emptied" "$(timeout 60 sh -c ': >/a/bkt/changed' && stat -c %s /a/bkt/changed)" 0
	delete $(ls -d /a/bkt/f/big* | head -20)
	until_ok 3600 "writing works again with the room of the one emptied" writes /a/bkt/again 20000000
	r=$(python3 w.py fill /a/bkt/g big 20000000 1000 90); echo "note $r, $(($(date +%s) - t2)) s after it"
	until_ok 7200 "and with that of 20 files deleted at the same time" writes /a/bkt/again2 20000000
	echo "note that is $(($(date +%s) - t2)) s after deleting them"
	checked "all is right"
	echo "note took $(($(date +%s) - t1)) s"
fi
[ $fails = 0 ] && echo PASSED
exit $fails
