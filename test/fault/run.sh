#!/bin/sh
# Runs the failure test in containers of its own, several at once.
#   test/fault/run.sh [RUNS] [AT ONCE] [flags of test/fault]
# e.g. test/fault/run.sh 8 4 -chunks 4 -for 60s
# Output goes to .lab/fault. The containers, and the data in them, are gone at
# the end.
set -eu
cd "$(dirname "$0")/../.."
runs=${1:-4}; [ $# -gt 0 ] && shift
many=${1:-4}; [ $# -gt 0 ] && shift
first=${FIRST_SEED:-$(date +%s)}
out=.lab/fault/$first
mkdir -p "$out" .lab/bin
arch=$(docker version -f '{{.Server.Arch}}')
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o ".lab/bin/sennit-$first" ./cmd/sennit
CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o ".lab/bin/fault-$first" ./test/fault
docker image inspect sennit-test >/dev/null 2>&1 || docker build -q -t sennit-test test >/dev/null
stop() {
	ids=$(docker ps -aq --filter "name=^sennit-fault-$first-")
	[ -z "$ids" ] || docker rm -f $ids >/dev/null
	rm -f ".lab/bin/sennit-${first:?}" ".lab/bin/fault-${first:?}"
}
trap stop EXIT
trap 'exit 1' INT TERM

i=0
while [ $i -lt "$runs" ]; do
	seed=$((first + i)); i=$((i + 1))
	docker run --rm --init --privileged --name "sennit-fault-$first-$seed" --memory 4g \
		-v "$PWD/.lab/bin/sennit-$first:/sennit:ro" -v "$PWD/.lab/bin/fault-$first:/fault:ro" \
		sennit-test /fault -seed $seed "$@" >"$out/$seed.log" 2>&1 &
	[ $((i % many)) -ne 0 ] || wait
done
wait
grep -h '^RESULT' "$out"/*.log || true
passed=$(grep -lx PASSED "$out"/*.log | wc -l | tr -d ' ')
echo "$passed of $runs runs passed; logs in $out"
[ "$passed" = "$runs" ]
