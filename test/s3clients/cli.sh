#!/bin/sh
# The AWS command line against a cluster, through two S3 servers.
# Run by test/s3clients.sh, in a container.
set -u
export AWS_ACCESS_KEY_ID=$KEY AWS_SECRET_ACCESS_KEY=$SECRET AWS_DEFAULT_REGION=us-east-1 AWS_PAGER= AWS_EC2_METADATA_DISABLED=true AWS_MAX_ATTEMPTS=1
fails=0; d=$(mktemp -d); cd "$d" || exit 1; b=cli-test
a() { aws --endpoint-url "$A" "$@"; }
z() { aws --endpoint-url "$B" "$@"; }
ok() { w=$1; shift; if out=$("$@" 2>&1); then echo "ok $w"; else echo "FAIL $w: $out"; fails=$((fails + 1)); fi; }
is() { if [ "$2" = "$3" ]; then echo "ok $1"; else echo "FAIL $1: got '$2', want '$3'"; fails=$((fails + 1)); fi; }
# The image has neither diff nor cmp.
sum() { sha256sum | cut -d" " -f1; }
all() { (cd "$1" && find . -type f -print0 | sort -z | xargs -0 sha256sum); }
same() { is "$1" "$(all src | sum)" "$(all back | sum)"; }
no() { w=$1 p=$2; shift 2; if out=$("$@" 2>&1); then echo "FAIL $w: it worked"; fails=$((fails + 1)); else case $out in *$p*) echo "ok $w";; *) echo "FAIL $w: $out"; fails=$((fails + 1));; esac; fi; }

aws --version
mkdir -p src/deep/er src/small; for i in $(seq 120); do echo "file $i" >src/small/$i; done
head -c 60000003 /dev/urandom >src/big; head -c 3000001 /dev/urandom >"src/deep/er/mid é+&.bin"; : >src/empty
ok "make a bucket" a s3 mb s3://$b
ok "list buckets" a s3 ls
ok "copy a folder, with a multipart upload" a s3 cp --recursive src s3://$b/x
ok "copy it back from the other server" z s3 cp --recursive s3://$b/x back
same "all content is right"
is "nothing left to sync" "$(a s3 sync src s3://$b/x)" ""
echo changed >src/deep/new; rm src/empty
ok "sync with deletions" a s3 sync --delete src s3://$b/x
rm -r back; ok "sync back" z s3 sync s3://$b/x back; same "right again"
ok "copy on the server" a s3 cp s3://$b/x/big s3://$b/copy
big=$(sum <src/big); is "its content" "$(z s3 cp s3://$b/copy - | sum)" "$big"
ok "move" a s3 mv s3://$b/copy s3://$b/moved
ok "upload from a pipe" sh -c "cat src/big | aws --endpoint-url $A s3 cp - s3://$b/piped"
is "a range" "$(z s3api get-object --bucket $b --key piped --range bytes=77-1000076 part --query ContentLength) $(sum <part)" "1000000 $(tail -c +78 src/big | head -c 1000000 | sum)"
for c in CRC32 CRC32C CRC64NVME SHA1 SHA256; do
	ok "$c in one piece" a s3 cp src/deep/new s3://$b/c/$c --checksum-algorithm $c
	ok "$c in parts" a s3 cp src/big s3://$b/c/$c-big --checksum-algorithm $c
	ok "$c checked when read" z s3 cp s3://$b/c/$c-big got --checksum-mode ENABLED; is "$c content" "$(sum <got)" "$big"
done
is "presigned link" "$(curl -sf "$(a s3 presign s3://$b/moved)" | sum)" "$big"
ok "metadata and storage headers" a s3api put-object --bucket $b --key m --body src/deep/new --metadata colour=blue,name=x --content-type text/x-test --cache-control no-cache --tagging 'a=1&b=2'
is "read back" "$(z s3api head-object --bucket $b --key m --query '[ContentType,CacheControl,Metadata.colour]' --output text | tr '\t' ' ')" "text/x-test no-cache blue"
is "tags" "$(z s3api get-object-tagging --bucket $b --key m --query 'length(TagSet)')" 2
no "only if it isn't there" PreconditionFailed a s3api put-object --bucket $b --key m --body src/deep/new --if-none-match '*'
is "attributes" "$(z s3api get-object-attributes --bucket $b --key moved --object-attributes ObjectSize ETag --query ObjectSize)" 60000003
ok "versions on" a s3api put-bucket-versioning --bucket $b --versioning-configuration Status=Enabled
echo one >v1; echo two >v2; ok "version 1" a s3 cp v1 s3://$b/v; ok "version 2" a s3 cp v2 s3://$b/v; ok "deleted" a s3 rm s3://$b/v
no "gone" 404 a s3 cp s3://$b/v got
id=$(z s3api list-object-versions --bucket $b --prefix v --query 'Versions[1].VersionId' --output text)
ok "the old one" z s3api get-object --bucket $b --key v --version-id "$id" got; is "has its content" "$(cat got)" one
ok "pages of a listing" a s3api list-objects-v2 --bucket $b --page-size 7
is "all of them" "$(a s3api list-objects-v2 --bucket $b --prefix x/small/ --page-size 7 --query 'length(Contents)')" 120
ok "lifecycle" a s3api put-bucket-lifecycle-configuration --bucket $b --lifecycle-configuration '{"Rules":[{"ID":"a","Status":"Enabled","Filter":{"Prefix":"tmp/"},"Expiration":{"Days":3},"AbortIncompleteMultipartUpload":{"DaysAfterInitiation":2}}]}'
is "lifecycle read" "$(z s3api get-bucket-lifecycle-configuration --bucket $b --query 'Rules[0].Expiration.Days')" 3
ok "policy" a s3api put-bucket-policy --bucket $b --policy "{\"Version\":\"2012-10-17\",\"Statement\":[{\"Effect\":\"Allow\",\"Principal\":\"*\",\"Action\":\"s3:GetObject\",\"Resource\":\"arn:aws:s3:::$b/m\"}]}"
sleep 6; is "read without a key" "$(curl -s $B/$b/m)" changed
no "a wrong key" 403 env AWS_SECRET_ACCESS_KEY=wrong aws --endpoint-url "$A" s3api head-bucket --bucket $b
no "no such bucket" NoSuchBucket a s3 ls s3://nothing-here
a s3api delete-objects --bucket $b --delete "$(a s3api list-object-versions --bucket $b --query '{Objects: [Versions,DeleteMarkers][].{Key:Key,VersionId:VersionId}}' --max-items 1000)" >/dev/null 2>err || { echo "FAIL delete all versions: $(cat err)"; fails=$((fails + 1)); }
ok "remove the bucket" a s3 rb s3://$b --force
no "it is gone" 404 z s3api head-bucket --bucket $b
echo "$fails failed"; [ $fails = 0 ]
