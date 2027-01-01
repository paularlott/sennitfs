#!/bin/sh
# Whatever a program was told is safe has to be there after its mount died. Six
# mounts at once, in each of which a program does everything in promises.py, which is
# every way to ask for that. Each mount is killed right after the program was told so
# by one of them. Another mount then looks. Four rounds have all 23 in turn: in the
# second a chunk server is killed as well, and in the third the active master. In a
# container, two minutes for each round. At the end eight make files without a
# sync: only those of the last moment may be lost.
#   test/promises.sh [ROUND...]
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-promises-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT; trap 'exit 1' INT TERM
	if [ -n "${SENNIT:-}" ]; then cp "$SENNIT" "$tmp/sennit"; else
		CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	fi
	cp test/promises.sh test/promises.py test/apart.sh "$tmp/"; chmod 755 "$tmp" "$tmp/sennit"
	docker run --rm --privileged --memory 8g --cpus 8 --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/promises.sh inside "${@:-1 2 3 4}"
	exit
fi
apk add -q python3 coreutils procps iproute2-tc >/dev/null
cd /data; bad=0
/t/sennit dev --dir /data/dev >dev.out 2>&1 & dev=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
grep -q "is running" dev.out || { cat dev.out; exit 1; }
kill $dev; wait $dev || true
. /t/apart.sh
cfg=/data/dev/m1.toml
on() { mkdir -p /m/$1; /t/sennit mount --config $cfg --path demo /m/$1 2>>/data/mount-$1.log & echo $! >$1.pid
	for i in $(seq 200); do grep -q " /m/$1 fuse" /proc/mounts && return; sleep 0.1; done; echo "FAIL no mount"; tail -5 mount-$1.log; exit 1; }
tc qdisc add dev lo root netem delay 1ms # so that there is a moment in which the masters don't know yet
on look
shift
for round in $*; do
	victim=
	case $((round % 3)) in
	2) victim=c$((1 + round % 4)) ;;
	0) victim=$(/t/sennit status --config $cfg | awk '/ active /{print $1; exit}') ;;
	esac
	ps=
	for m in 1 2 3 4 5 6; do
		on $round-$m
		python3 /t/promises.py run /m/$round-$m/$round-$m /data/log-$round-$m $(cat $round-$m.pid) $(((round - 1) * 6 + m - 1)) & ps="$ps $!"
	done
	[ -z "$victim" ] || { sleep 3; pkill -9 -f "run --config /data/dev/$victim.toml"; }
	wait $ps
	for m in 1 2 3 4 5 6; do umount -l /m/$round-$m; done
	ps=
	for m in 1 2 3 4 5 6; do python3 /t/promises.py check /m/look/$round-$m /data/log-$round-$m "round $round, mount $m, and ${victim:-nothing else}" & ps="$ps $!"; done
	for p in $ps; do wait $p || bad=1; done
	[ -z "$victim" ] || { /t/sennit run --config /data/dev/$victim.toml >>/data/dev/$victim.log 2>&1 & sleep 3; }
done
on burst
tc qdisc change dev lo root netem delay 20ms # so that they are made faster than they can be stored
python3 /t/promises.py burst /m/burst/burst /data/log-burst $(cat burst.pid)
umount -l /m/burst; tc qdisc change dev lo root netem delay 1ms; sleep 2
python3 /t/promises.py lost /m/look/burst /data/log-burst || bad=1
/t/sennit status --config $cfg | grep "CAN'T BE USED" && bad=1
kill $(cat look.pid); pkill sennit || true
[ $bad = 0 ] && echo PASSED
exit $bad
