#!/bin/sh
# The API of two web UI servers, with tokens from the command line. With OLD, the
# binary of the version before, the cluster is upgraded from that first.
#   test/api.sh [OLD]
set -eu
if [ "${1:-}" != inside ]; then
	cd "$(dirname "$0")/.."
	tmp=$(mktemp -d); name=sennit-api-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	export CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}')
	go build -o "$tmp/sennit" ./cmd/sennit
	[ -z "${1:-}" ] || cp "$1" "$tmp/old"
	cp test/api.sh "$tmp/"; chmod 755 "$tmp" "$tmp"/*
	timeout 200 docker run --rm --cap-add NET_ADMIN --name $name -v "$tmp:/t:ro" -v /data alpine:latest sh /t/api.sh inside
	exit
fi

fails=0
apk add -q curl iproute2
cd /data
/t/sennit key cluster >key
for i in 1 2 3; do ip addr add 10.9.0.$i/32 dev lo; done
for i in 1 2 3; do
	mkdir -p n$i/disk
	cat >n$i.toml <<-T
	name = "n$i"
	cluster_key_file = "key"
	masters = ["n1=10.9.0.1:7000", "n2=10.9.0.2:7000", "n3=10.9.0.3:7000"]
	data = "n$i"
	listen = "10.9.0.$i:7000"
	[master]
	[chunks]
	disks = ["n$i/disk"]
	[ui]
	listen = "10.9.0.$i:8080"
	tls = true
	T
done
run() { $2 run --config n$1.toml >>n$1.log 2>&1 & echo $! >n$1.pid; }
stop() { kill $(cat n$1.pid); wait $(cat n$1.pid) 2>/dev/null || true; }
s() { timeout 20 /t/sennit "$@" --config n1.toml; }
wait_ok() { for i in $(seq 120); do s status >st 2>/dev/null && [ "$(grep -cE ' (active|following) ' st)" = 3 ] && [ "$(grep -c ' up ' st)" = 3 ] && return; sleep 0.5; done; echo "FAIL not healthy in 60 s"; cat st; exit 1; }
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: $2, not $3"; fails=1; fi; }
# api N TOKEN METHOD PATH [BODY] prints the status, and leaves the answer in "out".
api() { curl -sk -o out -w '%{http_code}' -X $3 -H "Authorization: Bearer $2" -H 'Content-Type: application/json' -H 'X-SennitFS-Api-Version: 2027-01-01' ${5:+-d "$5"} https://10.9.0.$1:8080$4; }

if [ -f /t/old ]; then
	for i in 1 2 3; do run $i /t/old; done
	wait_ok
	s user create early --ui write >/dev/null
	for i in 1 2; do stop $i; run $i /t/sennit; wait_ok; done
	# The third has the version before, and would lose what it doesn't know.
	s user create tool --ui write --api >made 2>&1 || true
	s user list >list
	grep -q '^tool .* write *no token' list && { echo "FAIL a user with the API before all have the version"; fails=1; } || echo "ok no API before all have the version"
	s user delete tool >/dev/null 2>&1 || true
	stop 3; run 3 /t/sennit; wait_ok
	for i in $(seq 40); do grep -qh "all masters and chunk servers have this version" n?.log && break; sleep 0.5; done
	s user access early --ui write --api >/dev/null
else
	for i in 1 2 3; do run $i /t/sennit; done
	wait_ok
	s user create early --ui write --api >/dev/null
fi
token() { s user api-token $1 | awk '/^API token/ {print $3}'; }
t=$(token early)
for i in 1 2 3; do is "server $i knows the token" "$(api $i $t GET /api/overview)" 200; done
is "a bucket is created" "$(api 1 $t POST /api/buckets '{"name":"photos","copies":2,"quota":1000000}')" 201
is "another server has it" "$(api 2 $t GET /api/buckets/photos)" 200
is "only the quota is changed" "$(api 3 $t PATCH /api/buckets/photos '{"quota":5000}') $(grep -o '"copies":2' out) $(grep -o '"quota":5000' out)" '200 "copies":2 "quota":5000'
is "a file is uploaded" "$(api 1 $t PUT '/api/buckets/photos/files?name=a+b.txt' hello)" 201
is "and downloaded elsewhere" "$(api 2 $t GET '/api/buckets/photos/download?path=a%20b.txt') $(cat out)" "200 hello"
is "the path as the lists have it" "$(api 2 $t GET '/api/buckets/photos/files') $(grep -o '"key":"[^"]*"' out)" '200 "key":"a+b.txt"'
is "a user is created" "$(api 1 $t POST /api/users '{"name":"eyes","ui":"read","api":true}')" 201
r=$(token eyes); sleep 2.5 # the other servers know users for 2 s
is "who only reads can read" "$(api 2 $r GET /api/buckets)" 200
is "but not change" "$(api 2 $r DELETE /api/buckets/photos)" 403
is "a server that is up can't be removed" "$(api 1 $t DELETE /api/servers/n2)" 400
is "no token" "$(curl -sk -o out -w '%{http_code}' https://10.9.0.1:8080/api/overview)" 401
new=$(token early); sleep 2.5
for i in 1 2 3; do is "server $i has the new token only" "$(api $i $t GET /api/buckets) $(api $i $new GET /api/buckets)" "401 200"; done
s user access eyes --ui read >/dev/null; sleep 2.5
is "without --api the token ends" "$(api 1 $r GET /api/buckets) $(api 3 $r GET /api/buckets)" "401 401"
s user list
for i in 1 2 3; do stop $i; run $i /t/sennit; done; wait_ok
is "the token is there after all were restarted" "$(api 3 $new GET /api/buckets)" 200
is "the reference" "$(curl -sk -o out -w '%{http_code}' https://10.9.0.1:8080/apidocs/)" 200
[ $fails = 0 ] && echo PASS || { tail -5 n?.log; exit 1; }
