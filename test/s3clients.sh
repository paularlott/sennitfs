#!/bin/sh
# The AWS command line, boto3 and Ceph's S3 tests against a cluster of its own,
# all in containers. Downloads these programs into container images.
#   test/s3clients.sh [cli|sdk|ceph ...] [-- arguments for pytest]
# Ceph's tests also cover what SennitFS doesn't have: those that are known to fail
# are in s3clients/ceph-fails.txt, and only others count. OUT=FOLDER keeps the
# outputs.
set -eu
cd "$(dirname "$0")/.."
parts=; while [ $# -gt 0 ]; do case $1 in --) shift; break;; *) parts="$parts $1"; shift;; esac; done
tmp=$(mktemp -d); name=sennit-s3clients-$$; out=${OUT:-$tmp}; mkdir -p "$out"
trap 'docker rm -fv $name $name-cli $name-sdk $name-ceph >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
trap 'exit 1' INT TERM
CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
cp -r test/s3clients "$tmp/t"; chmod 755 "$tmp"
docker build -q -t sennit-s3clients test/s3clients >/dev/null
docker run -d --init --memory 6g --cpus 6 --name $name -v "$tmp:/t:ro" -v /data -w /data python:3.13-slim /t/sennit dev --dir /data/c --nfs=0 >/dev/null
for i in $(seq 100); do docker logs $name 2>&1 | grep -q "is running" && break; sleep 0.3; done
docker logs $name 2>&1 | grep -q "is running" || { docker logs $name; exit 1; }
s() { docker exec -e SENNIT_CONFIG=/data/c/m1.toml $name /t/sennit "$@"; }
for u in main alt tenant; do s user create $u --admin >"$tmp/$u"; done
key() { awk '/^access key/{print $3}' "$tmp/$1"; }
secret() { awk '/^secret key/{print $3}' "$tmp/$1"; }
cat >"$tmp/ceph.conf" <<X
[DEFAULT]
host = 127.0.0.1
port = 7790
is_secure = False
ssl_verify = False
[fixtures]
bucket prefix = t-{random}-
iam name prefix = s3-tests-
iam path prefix = /s3-tests/
X
for u in main alt tenant iam "iam root" "iam alt root"; do
	w=$u; case $u in iam*) w=main;; esac
	case $u in main | alt | tenant) h="s3 $u";; *) h=$u;; esac
	printf '[%s]\ndisplay_name = %s\nuser_id = %s\nemail = %s@example.com\napi_name = us-east-1\naccess_key = %s\nsecret_key = %s\ntenant =\naccount_id = none\n' \
		"$h" $w $w $w "$(key $w)" "$(secret $w)" >>"$tmp/ceph.conf"
done
chmod -R a+rX "$tmp"
ran=
for p in ${parts:-cli sdk ceph}; do
	case $p in
	cli) docker run --rm --init --memory 4g --name $name-cli --network container:$name -v "$tmp:/t:ro" -e KEY="$(key main)" -e SECRET="$(secret main)" -e A=http://127.0.0.1:7790 -e B=http://127.0.0.1:7791 --entrypoint sh amazon/aws-cli:latest /t/t/cli.sh >"$out/cli.txt" 2>&1 & ;;
	sdk) docker run --rm --init --memory 4g --name $name-sdk --network container:$name -v "$tmp:/t:ro" -e KEY="$(key main)" -e SECRET="$(secret main)" -e A=http://127.0.0.1:7790 -e B=http://127.0.0.1:7791 sennit-s3clients python /t/t/sdk.py >"$out/sdk.txt" 2>&1 & ;;
	ceph) docker run --rm --init --memory 4g --name $name-ceph --network container:$name -v "$tmp:/t:ro" -e S3TEST_CONF=/t/ceph.conf -w /ceph sennit-s3clients \
		pytest -q -n 12 --timeout 100 -m "not lifecycle_expiration and not lifecycle_transition and not bucket_logging and not cloud_transition and not cloud_restore" -p no:cacheprovider --tb=short -rA s3tests/functional/test_s3.py s3tests/functional/test_headers.py "$@" >"$out/ceph.txt" 2>&1 & ;;
	*) echo "no such part: $p" >&2; exit 1;;
	esac
	ran="$ran $p:$!"
done
bad=0
for x in $ran; do
	p=${x%%:*}; if wait ${x#*:}; then r=passed; else r=FAILED; fi
	if [ $p = ceph ]; then
		grep -E '^(FAILED|ERROR) ' "$out/ceph.txt" | sed -E 's/^[A-Z]+ [^:]+::([^ ]+).*/\1/' | sort -u >"$tmp/failed"
		grep -v '^#' test/s3clients/ceph-fails.txt | sort -u >"$tmp/known"
		new=$(comm -23 "$tmp/failed" "$tmp/known")
		if [ -z "$new" ] && grep -qE '[0-9]+ passed' "$out/ceph.txt"; then r="as known"; else r=FAILED; echo "$new" | sed 's/^/FAIL /'; fi
	fi
	[ "$r" != FAILED ] || bad=1
	echo "$p $r: $(tail -1 "$out/$p.txt")"
	[ $p = ceph ] || grep FAIL "$out/$p.txt" || true
done
docker logs $name 2>&1 | grep -iE "panic|fatal" || true
exit $bad
