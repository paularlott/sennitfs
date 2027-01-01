#!/bin/sh
# Times rm -rf through a mount, and checks that another mount sees the same. All
# in one container, with a delay added to each packet, as between machines.
#   test/remove.sh
# SENNIT is a binary to use instead of building one, DELAY the delay (0.2ms),
# FOLDERS how many (3000), with 7 small files in each, TIMES=1
# shows where the mount spends it.
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-remove-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	if [ -n "${SENNIT:-}" ]; then cp "$SENNIT" "$tmp/sennit"; else
		CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/remove.sh "$tmp/"
	docker run --rm --privileged --cpus 8 --memory 6g --name $name -v "$tmp:/t:ro" -v /data alpine:latest \
		sh /t/remove.sh inside "${DELAY:-0.2ms}" "${FOLDERS:-3000}" "${TIMES:-}"
	exit
fi
delay=$2; folders=$3; times=$4
apk add -q procps iproute2-tc python3 coreutils findutils
/t/sennit dev --dir /data/dev >/data/out 2>&1 &
for i in $(seq 100); do grep -q "is running" /data/out && break; sleep 0.3; done
grep -q "is running" /data/out || { cat /data/out; exit 1; }
# From here on without "sennit dev", which ends all when one ends.
pkill -f "sennit dev" || true; while pgrep -f "sennit (dev|run)" >/dev/null; do sleep 0.1; done
for i in m1 m2 m3 c1 c2 c3 c4; do /t/sennit run --config /data/dev/$i.toml >>/data/dev/$i.log 2>&1 & done
for i in $(seq 100); do /t/sennit status --config /data/dev/admin.toml 2>/dev/null | grep -q "last full check [0-9n]" && break; sleep 0.3; done
mount() { # folder
	mkdir -p $1; SENNIT_TIMES=/data/times${1##*/} /t/sennit mount --config /data/dev/mount.toml --path demo $1 2>>/data/mount.log & mnt=$!
	for i in $(seq 50); do grep -q " $1 fuse" /proc/mounts && return; sleep 0.1; done
	cat /data/mount.log; exit 1
}
mount /mnt/b; mount /mnt/a
python3 -c '
import os, sys
for n in range(int(sys.argv[1])):
    d = f"/mnt/a/one/{n // 300}/{n // 20 % 15}/{n}"
    os.makedirs(d)
    for k in range(7):
        with open(f"{d}/{k}.php", "w") as f:
            f.write(f"{n} {k}\n" * 40)
' $folders
sync -f /mnt/a
for c in two three four; do /t/sennit clone /mnt/a/one /mnt/a/$c >/dev/null; done
n=$(find /mnt/b/four | wc -l); echo "$n files and folders in each"
tc qdisc add dev lo root netem delay $delay
ok() { if [ "$2" = "$3" ]; then echo "ok   $1"; else echo "FAIL $1: got '$2', want '$3'"; fi; }
time_rm() { # what, folder
	[ -z "$times" ] || { kill -USR1 $mnt; sleep 0.3; }
	s=$(date +%s.%N); rm -rf $2; t=$(echo "$(date +%s.%N) - $s" | bc)
	echo "$1: $t s, $(echo "$n / $t" | bc) a second"
	[ -z "$times" ] || { rm -f /data/timesa; kill -USR1 $mnt; sleep 0.3; sed 's/^/  /' /data/timesa; }
	s=$(date +%s.%N); r=$(ls -d /mnt/b/${2##*/} 2>/dev/null || true)
	ok "the other mount doesn't see it, after $(echo "$(date +%s.%N) - $s" | bc) s" "$r" ""
}
time_rm "warm" /mnt/a/two
umount /mnt/a; mount /mnt/a
time_rm "just after mounting" /mnt/a/three
# One that the other mount is reading.
find /mnt/b/four -type f -exec cat {} + >/dev/null 2>&1 & 
time_rm "while the other mount reads it" /mnt/a/four; wait $!  || true
# The active master dies in the middle, and another takes over.
/t/sennit clone /mnt/a/one /mnt/a/five >/dev/null; rm -rf /mnt/a/five & rm=$!; sleep 0.7
m=$(/t/sennit status --config /data/dev/admin.toml 2>/dev/null | awk '$3 == "active" {print $1}' || true)
[ -n "$m" ] && pkill -9 -f "run --config /data/dev/$m.toml" && echo "killed $m" || echo "FAIL no master killed"
c=0; wait $rm || c=$?; ok "rm ends well with a master killed meanwhile" $c 0
ok "and all is gone" "$(ls -d /mnt/b/five 2>/dev/null)" ""
ok "the original is all there" "$(find /mnt/b/one | wc -l)" $n
ok "only that is left" "$(ls /mnt/b)" one
# The same by sennit remove: at once, and what is in it in the background.
admin() { /t/sennit "$@" --config /data/dev/admin.toml; }
files() { admin bucket list | awk 'NR == 1 {at = index($0, "ITEMS")} $1 == "demo" {print substr($0, at) + 0}'; }
at_once() { # what, folder, files that are left
	s=$(date +%s.%N); admin remove demo:${2##*/}; echo "$1: $(echo "$(date +%s.%N) - $s" | bc) s with the command"
	t=$(date +%s.%N); for i in $(seq 50); do [ -n "$(ls -d $2 /mnt/b/${2##*/} 2>/dev/null || true)" ] || break; sleep 0.01; done
	ok "no mount shows it $(echo "$(date +%s.%N) - $t" | bc) s later" "$(ls -d $2 /mnt/b/${2##*/} 2>/dev/null || true)" ""
	[ -z "${4:-}" ] || $4
	for i in $(seq 600); do [ "$(files)" = $3 ] && break; sleep 0.1; done
	ok "all in it is gone after $(echo "$(date +%s.%N) - $s" | bc) s" "$(files)" $3
}
/t/sennit clone /mnt/a/one /mnt/a/six >/dev/null; find /mnt/a/six /mnt/b/six | wc -l >/dev/null
for i in $(seq 300); do had=$(files); sleep 1; [ "$(files)" = "$had" ] && break; done
left=$((had - n)); echo "$had files and folders in the bucket"
at_once "sennit remove" /mnt/a/six $left
/t/sennit clone /mnt/a/one /mnt/a/seven >/dev/null; find /mnt/b/seven -type f -exec cat {} + >/dev/null
admin snapshot create demo s >/dev/null
at_once "of what is in a snapshot" /mnt/a/seven $left
ok "the snapshot has all of it" "$(find /mnt/b/.snapshots/s/seven | wc -l)" $n
/t/sennit clone /mnt/a/one /mnt/a/eight >/dev/null; find /mnt/b/eight -type f -exec cat {} + >/dev/null
kill_it() { m=$(admin status 2>/dev/null | awk '$3 == "active" {print $1}'); pkill -9 -f "run --config /data/dev/$m.toml"; echo "killed $m"; }
for x in m1 m2 m3; do pgrep -f "run --config /data/dev/$x.toml" >/dev/null || /t/sennit run --config /data/dev/$x.toml >>/data/dev/$x.log 2>&1 & done; sleep 4
at_once "with the active master killed right after" /mnt/a/eight $left kill_it
ok "the original is all there" "$(find /mnt/b/one | wc -l)" $n
s=$(date +%s.%N); sync -f /mnt/a; echo "sync after that: $(echo "$(date +%s.%N) - $s" | bc) s"
umount /mnt/a; mount /mnt/a
ok "and after mounting again" "$(ls /mnt/a)" one
grep -E "WARN|ERROR" /data/mount.log | cut -c1-200 | head || true
