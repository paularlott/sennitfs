#!/bin/sh
# Runs a whole cluster in a privileged container of its own with two FUSE mounts
# of it, each a process, and checks what is left when one is killed, when it is
# stopped while in use, and when the active master is.
#   test/mount.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-mount-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/mount.sh "$tmp/"
	timeout 280 docker run --rm --privileged --memory 6g --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/mount.sh inside
	exit
fi

fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
apk add -q rclone coreutils procps python3 rsync
cd /data
/t/sennit dev --dir /data/dev >dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
. /data/dev/s3-user
export RCLONE_CONFIG=/dev/null RCLONE_CONFIG_S_TYPE=s3 RCLONE_CONFIG_S_PROVIDER=Other RCLONE_CONFIG_S_ENDPOINT=http://127.0.0.1:7790 \
	RCLONE_CONFIG_S_ACCESS_KEY_ID=$AWS_ACCESS_KEY_ID RCLONE_CONFIG_S_SECRET_ACCESS_KEY=$AWS_SECRET_ACCESS_KEY
up() { # folder, flags: mounts, and sets pid
	mkdir -p $1 2>/dev/null || true
	/t/sennit mount --config /data/dev/mount.toml --path demo ${2:-} $1 2>>/data/mount$(echo $1 | tr / -).log & pid=$!
	for i in $(seq 100); do [ "$(stat -f -c %T $1 2>/dev/null)" = fuseblk ] || grep -q " $1 fuse" /proc/mounts && ls $1 >/dev/null 2>&1 && return; sleep 0.1; done
	echo "FAIL mount $1"; cat /data/mount*.log; exit 1
}
up /a; a=$pid
up /b; b=$pid

# Makes small files as rsync does, one folder after another, and prints the name
# of each once it is closed and renamed, with the time.
cat >/data/make.py <<'EOF'
import os, sys, time
to, seconds = sys.argv[1], float(sys.argv[2])
end, n = time.time() + seconds, 0
while time.time() < end:
    d = f"{to}/{n // 100}"
    if n % 100 == 0:
        os.makedirs(d)
    try:
        with open(f"{d}/.t{n}", "x") as f:
            f.write(f"file {n}\n" * 20)
        os.chmod(f"{d}/.t{n}", 0o640)
        os.rename(f"{d}/.t{n}", f"{d}/f{n}")
    except OSError as e:
        print("error", e, flush=True)
        break
    print(n, time.time(), flush=True)
    n += 1
EOF
# Which of the files make.py printed aren't there, and whole; and how long before
# the end the oldest of them was made.
cat >/data/check.py <<'EOF'
import sys
at, log = sys.argv[1:3]
made = [l.split() for l in open(log) if l[0].isdigit()]
end = float(made[-1][1])
lost, wrong = [], []
for n, t in made:
    try:
        if open(f"{at}/{int(n) // 100}/f{n}").read() != f"file {n}\n" * 20:
            wrong.append(n)
    except FileNotFoundError:
        lost.append(end - float(t))
print(f"{len(made)} made, {len(lost)} lost, {len(wrong)} wrong, the oldest {max(lost, default=0) * 1000:.0f} ms before the end", file=sys.stderr)
print("good" if not wrong and len(made) > 100 and max(lost, default=0) < float(sys.argv[3]) else "bad")
EOF

python3 make.py /a/s3 2 >s3.log
sleep 0.5 # S3 knows nothing of this machine: the master sees to it
is "S3 lists what the mount made" "$(rclone lsf -R --files-only S:demo/s3 | wc -l)" "$(wc -l <s3.log)"
echo by-s3 | rclone rcat S:demo/s3/0/new
is "and the mount what S3 made" "$(cat /a/s3/0/new)" by-s3
echo soon >/a/s3/0/soon
is "S3 reads a file made just now" "$(rclone cat S:demo/s3/0/soon)" soon

# Killed: what was closed a moment before may be lost, what was synced not.
python3 make.py /a/kill 5 >kill.log & maker=$!
sleep 2
python3 - <<'EOF'
import os
os.mkdir("/a/synced")
for n in range(50):
    f = os.open(f"/a/synced/f{n}", os.O_CREAT | os.O_WRONLY)
    os.write(f, b"kept"); os.fsync(f); os.close(f)
for n in range(50):
    open(f"/a/synced/g{n}", "w").write("kept")
d = os.open("/a/synced", os.O_RDONLY); os.fsync(d)
# In folders made just now: with a file, or the folder, all above it is synced.
for n in range(20):
    os.makedirs(f"/a/deep/f{n}/x/y"); os.makedirs(f"/a/deep/d{n}/x/y")
    f = os.open(f"/a/deep/f{n}/x/y/z", os.O_CREAT | os.O_WRONLY)
    os.write(f, b"kept"); os.fsync(f); os.close(f)
    d = os.open(f"/a/deep/d{n}/x/y", os.O_RDONLY); os.fsync(d); os.close(d)
EOF
kill -9 $a; wait $maker || true
is "a killed mount: all but the last moment is there" "$(python3 check.py /b/kill kill.log 0.5)" good
is "and all that was synced" "$(cat /b/synced/* | wc -c)" 400
is "in new folders as well" "$(cat /b/deep/f*/x/y/z | wc -c) $(ls -d /b/deep/d*/x/y | wc -l)" "80 20"
wait $a 2>/dev/null || true
up /a; a=$pid
is "it mounts again over the dead one" "$(ls /a/synced | wc -l)" 100

# Killed while it replaces files: each is the old or a new one, and whole.
cat >/data/replace.py <<'EOF'
import os, sys, time
to, end, n = sys.argv[1], time.time() + float(sys.argv[2]), 0
for d in range(20):
    os.makedirs(f"{to}/{d}")
    for f in range(20):
        open(f"{to}/{d}/{f}", "w").write(f"0 {d}/{f}\n" * 100)
os.sync()
time.sleep(1)
while time.time() < end:
    n += 1
    for d in range(20):
        for f in range(20):
            size = 100 if d or f else 5_000_000 # 40 MB: that one is saved in steps
            try:
                open(f"{to}/{d}/.{f}", "w").write(f"{n} {d}/{f}\n" * size)
                os.rename(f"{to}/{d}/.{f}", f"{to}/{d}/{f}")
            except OSError:
                sys.exit()
    print(n, flush=True)
EOF
cat >/data/whole.py <<'EOF'
import sys
to, least, bad = sys.argv[1], int(sys.argv[2]), 0
for d in range(20):
    for f in range(20):
        try:
            got = open(f"{to}/{d}/{f}").read()
            n = int(got.split(None, 1)[0])
            if got != f"{n} {d}/{f}\n" * (100 if d or f or not n else 5_000_000) or n < least: bad += 1
        except (OSError, ValueError, IndexError): bad += 1
print(bad, "bad")
EOF
python3 replace.py /a/repl 60 >repl.log & maker=$!
for i in $(seq 200); do [ "$(wc -l <repl.log)" -gt 1 ] && break; sleep 0.2; done
sleep 0.$(($$ % 10)); kill -9 $a; wait $maker || true
is "a killed mount: what it was replacing is there, old or new" "$(python3 whole.py /b/repl 0)" "0 bad"
[ "$(wc -l <repl.log)" -gt 1 ] || { echo "FAIL it replaced too little: $(wc -l <repl.log)"; fails=1; }
wait $a 2>/dev/null || true
up /a; a=$pid
python3 replace.py /a/repl2 5 >repl2.log
is "and replaced ones are with the other at once" "$(python3 whole.py /b/repl2 $(tail -n 1 repl2.log))" "0 bad"

# With --sync nothing is lost even so.
up /c --sync; c=$pid
python3 make.py /c/ksync 5 >ksync.log & maker=$!
sleep 2; kill -9 $c; wait $maker || true
is "a killed one with --sync: nothing closed is lost" "$(python3 check.py /b/ksync ksync.log 0.000001)" good
umount -l /c

# sennit clone with paths of a mount, of files made just before, does as rsync.
export SENNIT_CONFIG=/data/dev/admin.toml
mkdir -p /a/cp/x/.git /a/cp/log; python3 make.py /a/cp/s 1 >/dev/null
for i in 1 2 3; do echo $i >/a/cp/x/.git/$i; echo $i >/a/cp/$i.log; echo $i >/a/cp/log/$i; done
head -c 3000000 /dev/urandom >/a/cp/x/big; ln -s nowhere /a/cp/x/link; chmod 4751 /a/cp/x/big
(cd /a/cp && /t/sennit clone --exclude .git --exclude '/*.log' --chown 33:34 . ../cp1) # shows what it did
rsync -a --chown 33:34 --exclude .git --exclude '/*.log' /a/cp/ /a/cp2/
is "sennit clone and rsync make the same" "$(rsync -acni --delete /b/cp1/ /b/cp2/ 2>&1)" ""
is "  and it is the source" "$(rsync -rlptcni --delete --exclude .git --exclude '/*.log' /a/cp/ /a/cp1/ 2>&1)" ""
echo more >/a/cp1/x/more; echo other >/a/cp1/x/big
/t/sennit clone --delete --exclude .git --exclude '/*.log' --chown 33:34 /b/cp /b/cp1 >/dev/null
is "again with --delete" "$(rsync -acni --delete /a/cp2/ /a/cp1/ 2>&1)" ""
is "both mounts see it" "$(cat /a/cp1/x/big | md5sum)$(ls /a/cp1/x)" "$(cat /b/cp/x/big | md5sum)$(ls /b/cp2/x)"
is "a path elsewhere is refused" "$(/t/sennit clone /data /a/cp3 2>&1 | grep -c "isn't under")" 1
is "without a colon it is a path here" "$(cd /a && /t/sennit clone cp1 cp5 >/dev/null && rsync -acni --delete cp1/ cp5/ 2>&1)" ""
is "a path here and one in a bucket are refused" "$(/t/sennit clone --delete /a/cp1 demo:cp5 2>&1 | grep -c "give both as")$(/t/sennit clone --delete demo:cp1 /a/cp5 2>&1 | grep -c "give both as")" 11
ln -s cp5 /a/lnk; for c in remove promote; do is "$c takes no path here" "$(/t/sennit $c --config /data/dev/admin.toml /a/lnk 2>&1 | grep -c "isn't BUCKET:PATH")" 1; done
/t/sennit remove --config /data/dev/admin.toml demo:lnk >/dev/null
is "a link is removed, and not what it leads to" "$(ls -d /a/lnk 2>/dev/null)$(rsync -acni --delete /a/cp1/ /a/cp5/ 2>&1)" ""
unset SENNIT_CONFIG

# Stopped while programs use it: what was closed is saved before it ends.
python3 make.py /a/term 5 >term.log & maker=$!
sleep 2; kill -TERM $a; wait $maker || true; wait $a || true
is "stopped in use: nothing closed is lost" "$(python3 check.py /b/term term.log 0.000001)" good
umount -l /a 2>/dev/null || true
up /a; a=$pid
# Unmounted right after writing.
python3 make.py /a/um 1 >um.log; umount /a; wait $a
is "unmounted at once: nothing is lost" "$(python3 check.py /b/um um.log 0.000001)" good
up /a; a=$pid

# Another master takes over while both write.
python3 make.py /a/m1 14 >m1.log & x=$!
python3 make.py /b/m2 14 >m2.log & y=$!
sleep 3
(for i in 1 2 3 4 5 6 7 8; do /t/sennit clone --config /data/dev/admin.toml demo:cp1 demo:cp4/$i || echo "copy failed"; sleep 0.5; done) >cp.log 2>&1 & z=$!
active=$(SENNIT_CONFIG=/data/dev/admin.toml /t/sennit status | awk '$3 == "active" {print $1; exit}')
pid=$(pgrep -f "run --config /data/dev/$active.toml"); echo "pausing $active"
kill -STOP $pid; sleep 7; kill -CONT $pid # it learns only now that it isn't any more
wait $x $y $z
is "no copy failed" "$(grep -c failed cp.log)" 0
is "and all are whole" "$(for i in 1 2 3 4 5 6 7 8; do rsync -acni --delete /a/cp1/ /b/cp4/$i/ 2>&1; done)" ""
is "no program noticed" "$(cat m1.log m2.log | grep -c error)" 0
sleep 0.5
is "all of one's is with the other" "$(python3 check.py /b/m1 m1.log 0.000001)" good
is "and the other way" "$(python3 check.py /a/m2 m2.log 0.000001)" good
is "no file was kept under another name" "$(find /a -name '*.conflict-*' | wc -l)" 0
awk '{if (p && $2 - p > g) g = $2 - p; p = $2} END {printf "note the longest a program waited: %.1f s\n", g}' m1.log

umount /a; umount /b; wait $a $b || { echo "FAIL a mount ended badly"; fails=1; }
kill -INT $dev; wait $dev || true
[ $fails = 0 ] || { tail -20 /data/mount*.log | cut -c1-300; exit 1; }
