#!/bin/sh
# Data that Sennit 0.1.0 made is opened by this version: 3 masters and 3 chunk
# servers, the active master killed hard. The masters keep their places, and can
# be changed after that. It can go with the upgrade.go files.
#   test/upgrade.sh [COMMIT that made the data]
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-upgrade-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	export CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}')
	mkdir "$tmp/src" "$tmp/t"; git archive "${1:-fcbbfd6}" | tar -x -C "$tmp/src"
	(cd "$tmp/src" && go build -o "$tmp/t/sennit-old" ./cmd/sennit)
	go build -o "$tmp/t/sennit" ./cmd/sennit
	cp test/upgrade.sh "$tmp/t/"; chmod 755 "$tmp" "$tmp/t" "$tmp"/t/*
	timeout 200 docker run --rm --privileged --cpus 4 --memory 4g --name $name -v "$tmp/t:/t:ro" -v /data alpine:latest sh /t/upgrade.sh inside
	exit
fi
set +e

apk add -q coreutils procps
cd /data; fails=0
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=1; fi; }
/t/sennit-old dev --dir /data/dev --masters 3 --chunks 3 --disks 1 --s3 0 --nfs 0 >dev.out 2>&1 & d=$!
for i in $(seq 100); do grep -q "is running" dev.out && break; sleep 0.3; done
s() { b=$1 c=$2; shift 2; timeout 60 $b "$@" --config dev/$c.toml; }
mounted() { for i in $(seq 100); do grep -q " $1 fuse" /proc/mounts && return; sleep 0.1; done; echo "FAIL no mount $1"; }
s /t/sennit-old m1 bucket create files 
mkdir -p /a /b; /t/sennit-old mount --config dev/m1.toml --sync /a 2>m.log & mounted /a
mkdir /a/files/x; for i in $(seq 300); do head -c $((i * 997)) /dev/urandom >/a/files/x/$i; done; sync
(cd /a/files; sha256sum x/*) >sums
a=$(s /t/sennit-old m1 status | awk '$3 == "active" {print $1}'); echo "note active $a, killed hard"
pkill -9 -f "$a.toml"; sleep 1; umount /a; pkill -f "run --config"; kill $d 2>/dev/null; sleep 3
for i in m1 m2 m3 c1 c2 c3; do /t/sennit run --config dev/$i.toml >$i.log 2>&1 & done
for i in $(seq 60); do s /t/sennit m1 status 2>/dev/null | grep -q " active " && break; sleep 0.5; done
for i in $(seq 60); do [ "$(s /t/sennit m1 status | grep -c " up ")" = 3 ] && break; sleep 0.5; done
is "the same masters" "$(s /t/sennit m1 master list | cut -d= -f1 | tr '\n' ' ')" "m1 m2 m3 "
/t/sennit mount --config dev/m1.toml --sync /b 2>m2.log & mounted /b
is "all files are as they were" "$(cd /b/files; sha256sum -c --quiet /data/sums 2>&1)" ""
echo more >/b/files/more; is "and new ones can be written" "$(cat /b/files/more)" more
sed -e 's/^name = .*/name = "m4"/' -e 's#dev/m1#dev/m4#g' -e "s/^listen = .*/listen = \"127.0.0.1:7999\"/" -e '/^gossip/d' -e 's/:7780/:7781/' dev/m1.toml >dev/m4.toml
/t/sennit run --config dev/m4.toml >m4.log 2>&1 & sleep 2
s /t/sennit m1 master add m4=127.0.0.1:7999; is "a fourth" "$(s /t/sennit m1 master list | cut -d= -f1 | tr '\n' ' ')" "m1 m2 m3 m4 "
s /t/sennit m2 master remove --yes m1; is "without the first" "$(s /t/sennit m2 master list | cut -d= -f1 | tr '\n' ' ')" "m2 m3 m4 "
pkill -f "run --config"; sleep 3; for i in m2 m3 m4 c1 c2 c3; do /t/sennit run --config dev/$i.toml >>$i.log 2>&1 & done
for i in $(seq 60); do s /t/sennit m2 status 2>/dev/null | grep -q " active " && break; sleep 0.5; done; sleep 3
is "after another start" "$(cd /b/files; sha256sum -c --quiet /data/sums 2>&1)" ""
grep -h "level=\(ERROR\|WARN\)" m?.log c?.log | tail -20; [ $fails = 0 ] || tail -n 8 m?.log
exit $fails
