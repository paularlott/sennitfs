#!/bin/sh
# Mounts two of Sennit's NFS servers with Linux's client and uses them, in
# privileged containers of its own. Each suite has one, all at once.
#   run.sh [suite...]    basic3 basic4 users3 users4 bulk3 bulk4 locks lost
cd "$(dirname "$0")" || exit 1
arch=$(docker version -f '{{.Server.Arch}}') || exit 1
tmp=$(mktemp -d)
name=sennit-nfs-$$
[ $# -gt 0 ] || set -- basic3 basic4 users3 users4 bulk3 bulk4 locks lost
trap 'for s in $suites; do docker rm -f $name-$s >/dev/null 2>&1; done; rm -rf "$tmp"' EXIT
trap 'exit 1' INT TERM
suites=$*
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -o "$tmp/linuxtest" . || exit 1
cp suite.sh locks.py "$tmp/"
for s in $suites; do
	(timeout 240 docker run --rm --privileged --name $name-$s -v "$tmp:/t:ro" alpine:latest sh /t/suite.sh $s >"$tmp/$s.log" 2>&1
	echo $? >"$tmp/$s.status") &
done
wait
bad=0
for s in $suites; do
	if [ "$(cat "$tmp/$s.status")" = 0 ]; then
		echo "== $s: passed, $(grep -c '^ok ' "$tmp/$s.log") checks"
		grep '^note' "$tmp/$s.log"
	else
		bad=1
		echo "== $s: FAILED"
		grep -E '^(FAIL|note)' "$tmp/$s.log"
		echo "-- the end of its log:"
		tail -40 "$tmp/$s.log"
	fi
done
exit $bad
