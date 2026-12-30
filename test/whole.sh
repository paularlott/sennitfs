#!/bin/sh
# Times sennit clone of a folder as a whole, and what goes on until the clone is
# filled: reading it at once, and small synced changes elsewhere. In one
# container, with a delay added to each packet, as between machines.
#   test/whole.sh
# SENNIT is a binary to use instead of building one, DELAY the delay (0.2ms),
# FOLDERS how many (3000), with 7 small files in each.
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-whole-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	if [ -n "${SENNIT:-}" ]; then cp "$SENNIT" "$tmp/sennit"; else
		CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/whole.sh "$tmp/"
	timeout 280 docker run --rm --privileged --cpus 8 --memory 6g --name $name -v "$tmp:/t:ro" -v /data alpine:latest \
		sh /t/whole.sh inside "${DELAY:-0.2ms}" "${FOLDERS:-3000}"
	exit
fi
delay=$2; folders=$3; fails=0
apk add -q iproute2-tc python3 coreutils findutils rsync
/t/sennit dev --dir /data/dev --s3 0 --nfs 0 >/data/out 2>&1 &
for i in $(seq 100); do grep -q "is running" /data/out && break; sleep 0.3; done
grep -q "is running" /data/out || { cat /data/out; exit 1; }
mount() { mkdir -p $1; /t/sennit mount --config /data/dev/mount.toml --path demo $1 2>>/data/mount.log & for i in $(seq 50); do grep -q " $1 fuse" /proc/mounts && return; sleep 0.1; done; cat /data/mount.log; exit 1; }
mount /mnt/a; mount /mnt/b
python3 -c '
import os, sys
for n in range(int(sys.argv[1])):
    d = f"/mnt/a/one/{n // 300}/{n // 20 % 15}/{n}"
    os.makedirs(d)
    for f in range(7):
        with open(f"{d}/{f}.php", "w") as x: x.write(f"<?php // {n} {f}\n" * (f * 40 + 1))
' $folders
sync; echo "$(find /mnt/a/one | wc -l) files and folders"
tc qdisc add dev lo root netem delay $delay limit 100000
now() { date +%s.%N; }
since() { echo "$(now) - $1" | bc | sed 's/^\./0./'; }
s() { /t/sennit "$@" --config /data/dev/admin.toml; }
left() { s status | awk '/^clones being filled/ {print $4; f=1} END {if (!f) print 0}'; }
filled() { while [ "$(left)" != 0 ]; do sleep 0.05; done; }
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
cat >/data/sync.py <<'P'
import os, sys, time
f = os.open("/mnt/b/small", os.O_RDWR | os.O_CREAT); t = []
end = time.time() + float(sys.argv[1])
while time.time() < end:
    a = time.time(); os.pwrite(f, os.urandom(4096), 0); os.fsync(f); t.append(time.time() - a)
t.sort(); print(f"{len(t)/float(sys.argv[1]):.0f} synced writes a second, half within {t[len(t)//2]*1000:.1f} ms, 99% within {t[len(t)*99//100]*1000:.1f} ms, all within {t[-1]*1000:.1f} ms")
P
echo "alone: $(python3 /data/sync.py 2)"
for n in 1 2 3; do t=$(now); /t/sennit clone --chown 33:33 /mnt/a/one /mnt/a/c$n | sed "s/$/, with the command $(since $t) s/"; t=$(now); filled; echo "  filled $(since $t) s later"; done
/t/sennit clone /mnt/a/one /mnt/a/c4; echo "while a clone is filled: $(python3 /data/sync.py 2)"; filled
/t/sennit clone /mnt/a/one /mnt/a/c5; t=$(now); n=$(rsync -ani --delete /mnt/a/one/ /mnt/a/c5/ | wc -l); echo "compared by rsync at once: $(since $t) s"; is "nothing differs" "$n" 0
/t/sennit clone /mnt/a/one /mnt/a/c6; t=$(now); n=$(find /mnt/b/c6 -name '*.php' -print0 | xargs -0 cat | wc -c); echo "all read by another mount at once: $(since $t) s"
/t/sennit clone /mnt/a/one /mnt/a/c7; t=$(now); rm -rf /mnt/a/c7; echo "removed at once: $(since $t) s"
/t/sennit clone /mnt/a/one /mnt/a/c8; t=$(now); rm -rf /mnt/a/one; echo "source removed at once: $(since $t) s"; filled
is "content of all" "$(rsync -acni --delete /mnt/a/c1/ /mnt/a/c8/ | grep -vc '^\.[fd]\.*\(og\)*\.* ' || true)" 0
exit $fails
