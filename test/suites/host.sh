# Sourced by test/posix.sh and test/nfs-suites.sh, at the top of the tree. Runs
# the script again in a privileged container of its own, made from an image with
# the suites built in. SUITES_OUT=folder keeps the results and the logs.
in_container() { # part of the name, script, its arguments
	part=$1 script=$2; shift 2
	image=sennit-suites:$(cksum <test/suites/Dockerfile | cut -d' ' -f1)
	docker image inspect $image >/dev/null 2>&1 || docker build -t $image - <test/suites/Dockerfile
	tmp=$(mktemp -d); name=sennit-suites-$part-$$
	trap 'docker rm -fv $name >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
	trap 'exit 1' INT TERM
	CGO_ENABLED=0 GOOS=linux GOARCH=$(docker version -f '{{.Server.Arch}}') go build -o "$tmp/sennit" ./cmd/sennit
	cp test/$script test/suites/run.py test/suites/*.txt "$tmp/"
	mkdir -p "$tmp/out"
	status=0
	timeout ${LIMIT:-480} docker run --rm --privileged --cpus 4 --memory 6g --name $name -e SUITES_ON="${SUITES_ON:-}" \
		-v "$tmp:/t:ro" -v "$tmp/out:/out" -v /data $image sh /t/$script inside "$@" || status=$?
	if [ -n "${SUITES_OUT:-}" ]; then mkdir -p "$SUITES_OUT" && cp "$tmp/out/"* "$SUITES_OUT/"; fi
	return $status
}
