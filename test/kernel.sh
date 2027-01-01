#!/bin/sh
# What the kernel keeps of a mount for long, and that it isn't old: two mounts of
# three servers, one behind a cable of its own that is pulled, that hangs, and that
# sees masters change. In a container, about a minute.
#   test/kernel.sh
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-kernel-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT; trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/kernel.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	docker run --rm --privileged --memory 4g --cpus 6 --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/kernel.sh inside
	exit
fi
command -v python3 >/dev/null && command -v ip >/dev/null || apk add -q coreutils iproute2 python3 procps >/dev/null
mkdir -p /data; cd /data; bad=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; bad=1; fi; }
end() { umount -l /a /b 2>/dev/null || true; kill -9 $(cat a.pid b.pid n?.pid) 2>/dev/null || true; for m in 1 2 3 4; do ip netns del n$m 2>/dev/null || true; ip link del p$m 2>/dev/null || true; done; ip link del br1 2>/dev/null || true; }
trap end EXIT
ip link add br1 type bridge; ip link set br1 up
for m in 1 2 3 4; do
	ip netns add n$m; ip -n n$m link set lo up
	ip link add p$m type veth peer name e1 netns n$m
	ip link set p$m master br1 up
	ip -n n$m addr add 10.9.1.$m/24 dev e1; ip -n n$m link set e1 up
done
/t/sennit key cluster >key; chmod 600 key
for m in 1 2 3 4; do
	cat >n$m.toml <<T
name = "n$m"
cluster_key_file = "/data/key"
masters = ["n1=10.9.1.1:7700", "n2=10.9.1.2:7700", "n3=10.9.1.3:7700"]
T
	[ $m = 4 ] || cat >>n$m.toml <<T
data = "/data/n$m"
listen = "10.9.1.$m:7700"
[master]
[chunks]
disks = ["/data/d$m"]
T
done
run() { ip netns exec n$1 /t/sennit run --config /data/n$1.toml >>/data/n$1.log 2>&1 & echo $! >/data/n$1.pid; }
for m in 1 2 3; do run $m; done
s() { ip netns exec n1 /t/sennit "$@" --config /data/n1.toml; }
well() { for i in $(seq 120); do [ "$(s status 2>/dev/null | grep -c ' up ')" = 3 ] && s status | grep -q " active " && return; sleep 0.5; done; s status; }
well; s bucket create --copies 2 demo >/dev/null
mkdir -p /a /b
mnt() { nsenter --net=/run/netns/n$1 /t/sennit mount --config /data/n$1.toml --path demo /$2 >>/data/$2.log 2>&1 & echo $! >$2.pid; for i in $(seq 100); do grep -q " /$2 fuse" /proc/mounts && return; sleep 0.1; done; echo "FAIL no mount at /$2"; cat /data/$2.log; exit 1; }
mnt 4 a; mnt 1 b

mkdir -p /b/d/e
for n in $(seq 200); do echo "was $n" >/b/d/e/f$n; done; sync -f /b
look() { find /a/d -type f -exec stat -c '%n %s %a' {} + | sort; }
sleep 1; look >/dev/null; sleep 1.5; look >want

# It has them, without the mount: that hangs here. But for folders' names, which it
# asks for after a second, so this is in the folder already.
cat >hang.py <<'P'
import os, signal, time
pid = int(open('/data/a.pid').read())
os.chdir('/a/d/e'); names = [f'f{n}' for n in range(1, 201)]
for n in names: os.stat(n)
time.sleep(3)
os.kill(pid, signal.SIGSTOP)
# By another process, as nothing wakes this one while it waits for the mount.
if os.fork() == 0: time.sleep(3); os.kill(pid, signal.SIGCONT); os._exit(0)
t = time.time()
for n in names: os.stat(n)
print('kept' if time.time() - t < 1 else 'asked')
os.kill(pid, signal.SIGCONT)
P
is "after 3 s the kernel still has 200 files" "$(python3 hang.py)" kept

# What another machine does, seen here, and how long that takes.
cat >sees.py <<'P'
import os, random, sys, time
A, B = '/a/d/e/', '/b/d/e/'
worst = {}
def sees(what, fn):
    t = time.time()
    while not fn():
        if time.time() - t > 5: print('never seen:', what); sys.exit()
        time.sleep(0.0005)
    worst[what] = max(worst.get(what, 0), time.time() - t)
def stat(p):
    try: return os.stat(p)
    except FileNotFoundError: return None
for n in range(1, 60):
    f = f'f{n}'; os.stat(A + f)
    k = n % 4
    if k == 0:
        fd = os.open(B + f, os.O_WRONLY | os.O_TRUNC); os.write(fd, b'x' * n); os.fsync(fd); os.close(fd)
        sees('written', lambda: stat(A + f).st_size == n and open(A + f).read() == 'x' * n)
    elif k == 1:
        os.chmod(B + f, 0o600); sees('mode', lambda: stat(A + f).st_mode & 0o777 == 0o600)
    elif k == 2:
        open(B + 'tmp', 'w').write('new ' * n); os.rename(B + 'tmp', B + f)
        sees('replaced', lambda: stat(A + f).st_size == 4 * n and open(A + f).read() == 'new ' * n)
    else:
        os.unlink(B + f); sees('removed', lambda: stat(A + f) is None)
for n in range(20):
    stat(A + f'n{n}'); open(B + f'n{n}', 'w').write('x')
    sees('made', lambda: stat(A + f'n{n}') is not None)
for n in range(40):
    os.listdir(A); os.listdir(A); open(B + f'l{n}', 'w').close(); sees('new one listed', lambda: f'l{n}' in os.listdir(A))
    os.listdir(A); os.unlink(B + f'l{n}'); sees('removed one not listed', lambda: f'l{n}' not in os.listdir(A))
print('seen'); print('note longest, in ms:', ', '.join(f'{k} {v*1000:.0f}' for k, v in worst.items()), file=sys.stderr)
P
is "written, mode, replaced, removed, made and listed are seen" "$(python3 sees.py)" seen

# Much at once from there, while all is looked at here. Then both are the same.
cat >churn.py <<'P'
import os, random, sys, time
end = time.time() + float(sys.argv[1]); D = '/b/d/e/'; n = 0
while time.time() < end:
    f = D + f'c{random.randrange(60)}'; k = random.randrange(5); n += 1
    try:
        if k < 2: open(f, 'w').write('y' * random.randrange(3000))
        elif k == 2: os.chmod(f, random.choice([0o600, 0o640, 0o644]))
        elif k == 3: os.rename(f, D + f'c{random.randrange(60)}')
        else: os.unlink(f)
    except FileNotFoundError: pass
print('note', n, 'changes', file=sys.stderr)
P
python3 churn.py 8 & c=$!
looks=0; while kill -0 $c 2>/dev/null; do cat /a/d/e/c* >/dev/null 2>&1 || true; stat /a/d/e/c* >/dev/null 2>&1 || true; looks=$((looks+1)); done; echo "note looked $looks times"
same() { # within so many seconds, as names that weren't there are asked for after one
	t=$(date +%s); while :; do
		(cd /a/d/e && stat -c '%n %s %a %h %Y' * && cat * | md5sum) >x.a 2>&1 || true; (cd /b/d/e && stat -c '%n %s %a %h %Y' * && cat * | md5sum) >x.b 2>&1 || true
		cmp -s x.a x.b && { echo same; return; }; [ $(($(date +%s) - t)) -ge $1 ] && { diff x.a x.b | head -5; return; }; sleep 0.1; done; }
is "after that both mounts have the same" "$(same 2)" same

# The cable of a is pulled, while programs are in a folder of it. What it can't be
# sure of it mustn't show.
python3 - <<'P' &
import os, time
os.chdir('/a/d/e'); time.sleep(0.5); bad = 0; end = time.time() + 14
while time.time() < end:
    try: os.getcwd()
    except OSError: bad += 1
    time.sleep(0.05)
open('/data/cwd', 'w').write(str(bad))
P
p=$!
old=$(stat -c %s /a/d/e/f100 /a/d/e/f101 /a/d/e/f102 | tr '\n' ' '); sleep 2
ip link set p4 down; began=$(date +%s%N)
echo "this is another content" >/b/d/e/f100; chmod 600 /b/d/e/f101; rm /b/d/e/f102
echo "note changes with the cable pulled took $((($(date +%s%N) - began) / 1000000)) ms"
sleep 1.5
for f in f100 f101 f102; do { timeout 2 stat -c %s%a /a/d/e/$f >o.$f 2>&1 || echo "exit $?" >>o.$f; } & w="${w:-} $!"; done; wait $w
is "1.5 s after the cable was pulled nothing old is shown" "$(cat o.f100 o.f101 o.f102 | tr '\n' ' ')" "exit 124 exit 124 exit 124 "
ip link set p4 up; well
t=$(date +%s); for i in $(seq 200); do timeout 5 stat /a/d/e/f100 >/dev/null 2>&1 && break; sleep 0.1; done; echo "note back after $(($(date +%s) - t)) s"
is "with the cable back it has what is there" "$(stat -c %s /a/d/e/f100) $(stat -c %a /a/d/e/f101) $(stat /a/d/e/f102 2>&1 | grep -c 'No such')" "24 600 1"
is "and both mounts have the same" "$(same 2)" same

# The active master is killed while things change.
python3 churn.py 6 & c=$!
sleep 1; m=$(s status | awk '/ active /{print $1; exit}'); echo "note killing $m, the active master"; m=${m#n}; kill -9 $(cat n$m.pid)
while kill -0 $c 2>/dev/null; do stat /a/d/e/c* >/dev/null 2>&1 || true; done
is "after another master took over both mounts have the same" "$(same 3)" same
run $m
wait $p; is "a program in a folder there always knew where it is, times not" "$(cat cwd)" 0
exit $bad
