#!/bin/sh
# Uses a running cluster over S3 with rclone, through two servers.
#   test/s3.sh USER_FILE S3_URL OTHER_S3_URL
# USER_FILE is the one `sennit dev` writes. Works in a bucket of its own, which
# it removes.
set -eu
. "$1"
export RCLONE_CONFIG=/dev/null
for r in A=$2 B=$3; do
	n=${r%%=*}
	export "RCLONE_CONFIG_${n}_TYPE=s3" "RCLONE_CONFIG_${n}_PROVIDER=Other" "RCLONE_CONFIG_${n}_ENDPOINT=${r#*=}" \
		"RCLONE_CONFIG_${n}_ACCESS_KEY_ID=$AWS_ACCESS_KEY_ID" "RCLONE_CONFIG_${n}_SECRET_ACCESS_KEY=$AWS_SECRET_ACCESS_KEY"
done
tmp=$(mktemp -d); b=test-$$
trap 'rclone purge A:$b 2>/dev/null || true; rm -rf "$tmp"' EXIT
step() { echo "ok $1"; }
mkdir -p "$tmp/src/small" "$tmp/src/deep/er"
i=0; while [ $i -lt 300 ]; do echo "file $i" >"$tmp/src/small/$i"; i=$((i + 1)); done
head -c 157286413 /dev/urandom >"$tmp/src/big"
head -c 3000001 /dev/urandom >"$tmp/src/deep/er/mid é+&.bin"
: >"$tmp/src/empty"

rclone mkdir A:$b
rclone copy "$tmp/src" A:$b/x --transfers 8 --s3-chunk-size 8M --s3-upload-cutoff 16M; step "copy, with a 150 MiB multipart upload"
rclone check "$tmp/src" B:$b/x --download 2>/dev/null; step "all content is right through the other server"
rclone copy "$tmp/src/big" A:$b/again --s3-chunk-size 5M --s3-upload-cutoff 5M; step "the same content once more"
rclone cat B:$b/x/big --offset 77777777 --count 1234567 | cmp - "$(tail -c +77777778 "$tmp/src/big" | head -c 1234567 >"$tmp/part"; echo "$tmp/part")"; step "a range"
rclone copyto A:$b/x/big A:$b/copy; rclone cat B:$b/copy | cmp - "$tmp/src/big"; step "server-side copy"
rclone moveto B:$b/x/small A:$b/moved; [ "$(rclone lsf A:$b/moved | wc -l)" -eq 300 ]; step "move of a folder"
echo changed >"$tmp/src/deep/new"; rm "$tmp/src/empty"; rm -r "$tmp/src/small"
rclone sync "$tmp/src" B:$b/x; rclone check "$tmp/src" A:$b/x --download 2>/dev/null; step "sync, with deletions"
rclone purge A:$b; ! rclone lsf B:$b 2>/dev/null; step "purge"
