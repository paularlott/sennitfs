#!/bin/sh
# Uses every command but mount (see mount.sh) on a small cluster of its own,
# on ports from 17700 (or PORT) and in a temporary folder.
#   test/cli.sh
set -eu
cd "$(dirname "$0")/.."
tmp=$(mktemp -d); s=$tmp/sennit; dev=
trap '[ -z "$dev" ] || { kill $dev; wait $dev || true; }; rm -rf "$tmp"' EXIT
go build -o "$s" ./cmd/sennit
unset SENNIT_CONFIG
export SENNIT_NAME=wrong SENNIT_DATA=/nowhere # dev mustn't pass these on
bad=0
ok() { echo "ok $1"; }
fail() { echo "FAILED $1: $out"; bad=1; }
# has WHAT PATTERN COMMAND...: it succeeds and prints a line like that.
has() { w=$1 p=$2; shift 2; if out=$("$s" "$@" 2>&1) && echo "$out" | grep -Eq -- "$p"; then ok "$w"; else fail "$w"; fi; }
# no WHAT PATTERN COMMAND...: it fails and says so.
no() { w=$1 p=$2; shift 2; if out=$("$s" "$@" 2>&1); then fail "$w"; elif echo "$out" | grep -Eq -- "$p"; then ok "$w"; else fail "$w"; fi; }

"$s" dev --dir "$tmp/dev" --port "${PORT:-17700}" --masters 3 --chunks 3 --disks 1 --s3 1 --nfs=1 >"$tmp/out" 2>&1 & dev=$!
i=0; until grep -q "SennitFS is running" "$tmp/out"; do i=$((i + 1)); [ $i -lt 60 ] && kill -0 $dev || { cat "$tmp/out"; exit 1; }; sleep 1; done
ok "dev"
unset SENNIT_NAME SENNIT_DATA
c=$tmp/dev/m1.toml

has "help" "^   bucket " --help
has "help of a command" "--copies string" bucket create --help
has "version" "version ." --version
has "version, as a command" "^sennit version [0-9]+\.[0-9]+\.[0-9]+" version
has "key cluster" "^[A-Za-z0-9+/]{43}=$" key cluster
has "completion" sennit completion bash
no "no configuration" "Give --config" status
cp "$c" "$tmp/dev/sennit.toml"; was=$PWD; case $s in /*) ;; *) s=$was/$s ;; esac; cd "$tmp/dev"
has "the one in the current folder" "^m1 " status
cd "$was"; rm "$tmp/dev/sennit.toml"
no "one dash" "two dashes: --config" status -config "$c"
no "unknown command" "status" statu --config "$c"
no "unknown command in a group" "create" bucket creat x --config "$c"
no "unknown flag" "unknown flag: --copy" bucket create x --copy 2 --config "$c"
no "too many arguments" "too many" status now --config "$c"

has "--config first" active --config "$c" status
has "--config last" active status --config "$c"
has "--config=" active status --config="$c"
has "-c" active status -c "$c"
# Without a file, as flags and in the environment.
port=${PORT:-17700}; m=127.0.0.1:$port; k=$tmp/dev/cluster.key
has "no file, flags" active status --masters m1=$m --masters m2=127.0.0.1:$((port + 2)) --masters m3=127.0.0.1:$((port + 4)) --cluster-key-file "$k"
no "no file, no key" "key" status --masters m1=$m
export SENNIT_MASTERS="m1=$m,m2=127.0.0.1:$((port + 2)),m3=127.0.0.1:$((port + 4))" SENNIT_CLUSTER_KEY_FILE="$k"
has "no file, environment" active status
has "the key of a part goes before it, as a flag" active status --key-file "$tmp/dev/admin.key"
no "both kinds of key" "both given" status --key-file "$tmp/dev/admin.key" --cluster-key-file "$k"
no "a flag goes before it" "isn't name=host:port" status --masters nonsense
unset SENNIT_MASTERS SENNIT_CLUSTER_KEY_FILE
has "run lists settings" "SENNIT_MASTER_FLUSH_EVERY, cfg: master.flush_every" run --help
no "run, no unit" "invalid duration" run --config "$c" --master-flush-every 3
no "run, never flushing" "can't be negative" run --config "$c" --master-flush-every=-1s
no "run, for a role that isn't there" "no \[chunks\] section" run --config "$c" --chunks-flush-every 3s

# A disk of this machine may be nearly full, which is a warning.
out=$("$s" status --check --config "$c" 2>&1) && code=0 || code=$?
case "$code $out" in "0 SENNITFS OK: "*" | masters_up=3;"* | "1 SENNITFS WARNING: "*) ok "status --check" ;; *) fail "status --check ($code)" ;; esac
out=$("$s" status --check --config /nowhere.toml 2>&1) && code=0 || code=$?
case "$code $out" in "3 SENNITFS UNKNOWN: "*) ok "  without a configuration" ;; *) fail "  without a configuration ($code)" ;; esac
out=$("$s" status --check --timeout 2s --masters m1=127.0.0.1:1 --cluster-key-file "$k" 2>&1) && code=0 || code=$?
case "$code $out" in "2 SENNITFS CRITICAL: "*) ok "  nobody there" ;; *) fail "  nobody there ($code)" ;; esac
no "alert test, nobody to tell" "not configured to send alerts" alert test --config "$c"
no "  by all of them" "m3: not configured to send alerts" alert test --all --config "$c"

export SENNIT_CONFIG="$c"
has "SENNIT_CONFIG" active status

has "bucket create" "" bucket create one
has "  with 2 copies unless given" "^one +2 " bucket list
has "bucket create, all flags" "" bucket create --copies 3 two --uid 1000 --gid 1001 --file-mode 0640 --dir-mode 2750
has "  has its copies" "^two +3 " bucket list
no "bucket create, again" "exist" bucket create one
no "bucket create, no name" "missing required argument: name" bucket create
no "bucket create, wrong mode" "isn't a mode" bucket create x --file-mode 0888
no "bucket create, mode too large" "isn't a mode" bucket create x --dir-mode 17777
no "bucket create, wrong uid" "" bucket create x --uid -1
has "bucket create, write copies" "" bucket create --copies 3 --write-copies 3 all3
has "  has them" "^all3 +3 +3 " bucket list
no "bucket create, more to write than there are" "from 1 to the number of copies" bucket create --copies 2 --write-copies 3 x
has "bucket set" "" bucket set one --copies 3
has "  a write still waits for 2" "^one +3 +2 " bucket list
has "bucket set, write copies" "" bucket set one --copies 3 --write-copies 1
has "  changed" "^one +3 +1 " bucket list
no "bucket set, 0 to write" "from 1 to the number of copies" bucket set one --copies 3 --write-copies 0
has "  changed" "^one +3 " bucket list
no "bucket set, nothing to change" "nothing to change" bucket set one
no "bucket set, not a number" "has to begin with the number" bucket set one --copies many
has "bucket set, quota" "" bucket set one --quota 5GB
has "  in the list" "^one .* 4\.7 GiB " bucket list
no "bucket set, not a size" "." bucket set one --quota lots
has "bucket set, permissions" "" bucket set one --permissions posix
has "  in the list" "^one .* posix " bucket list
no "bucket set, no such permissions" "bucket or posix" bucket set one --permissions nfs
has "bucket set, permissions back" "" bucket set one --permissions bucket
has "bucket set, no quota" "" bucket set one --quota none
has "bucket create, versions" "" bucket create --versioning on old1
has "  in the list" "^old1 .* on " bucket list
has "bucket set, no more versions" "" bucket set old1 --versioning suspended
has "bucket set, locks" "" bucket set old1 --versioning on --object-lock "governance 30d"
no "bucket set, versions of locked ones" "lock" bucket set old1 --versioning suspended
no "bucket set, no such lock" "." bucket set old1 --object-lock forever
has "bucket delete-versions" "^0 deleted" bucket delete-versions old1
has "bucket lifecycle, none" "nothing is deleted" bucket lifecycle old1
has "bucket lifecycle" "^tmp/ .*delete files after 7 days" bucket lifecycle old1 --prefix tmp/ --expire 7d --uploads 3d
has "bucket lifecycle, one more" "^all .*after 90 days except the newest 3" bucket lifecycle old1 --old-versions 90d --keep 3
no "bucket lifecycle, nothing said" "what is deleted, and when" bucket lifecycle old1 --rule x --keep 3
no "bucket lifecycle, no such rule" "no rule" bucket lifecycle old1 --remove none
has "bucket lifecycle --remove" "^all " bucket lifecycle old1 --remove tmp/
has "bucket lifecycle --clear" "nothing is deleted" bucket lifecycle old1 --clear
has "bucket policy, none" "no policy" bucket policy old1
echo '{"Statement":{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::old1/pub/*"}}' >"$tmp/policy"
has "bucket policy --set" "" bucket policy old1 --set "$tmp/policy"
has "  is there" "old1/pub" bucket policy old1
no "bucket policy, of another bucket" "Resource" bucket policy one --set "$tmp/policy"
has "bucket policy --clear" "" bucket policy old1 --clear
has "bucket delete, with locks" "" bucket delete old1
disk1=$("$s" server list | awk '$1=="c1"{print $4}')
has "server tag" "" server tag c1 dc=mel rack=1
has "server tag, one disk" "" server tag c1 "$disk1" ssd
has "  in the list" "^c1 .* dc=mel rack=1 ssd$" server list
has "  in status" "^c1 .* dc=mel rack=1 ssd$" status
has "server untag" "" server untag c1 rack=1
has "  no longer there" "^c1 .*[0-9] +dc=mel ssd$" server list
no "server tag, no tag" "too few arguments|which tags" server tag c1
no "server tag, only a disk" "no tags given" server tag c1 "$disk1"
no "server tag, not a tag" "can't be a tag" server tag c1 a+b
no "server tag, no such server" "server c9" server tag c9 ssd
no "server tag, no such disk" "disk /nowhere on c1" server tag c1 /nowhere ssd
has "bucket create, a rule" "" bucket create --copies "1 dc=mel+ssd, 1" rule1
has "  in the list" "^rule1 +1 dc=mel.ssd, 1 +2 +- " bucket list
no "bucket create, unknown tag" "There are: dc=mel, ssd" bucket create --copies "2 sdd" xyz
has "bucket set, archive" "" bucket set rule1 --archive-copies 2 --archive-after 12h 
has "  in the list" "^rule1 .* 2 after 12h" bucket list
has "bucket set, archive later" "" bucket set rule1 --archive-after 3d
has "  in the list" "^rule1 .* 2 after 3d" bucket list
no "bucket set, too few archived" "fewer than the 2 that a write waits for" bucket set rule1 --archive-copies "1 ssd"
no "bucket set, wrong time" "isn't a time" bucket set rule1 --archive-after soon
no "bucket set, archive without where" "archive-copies is missing" bucket set one --archive-after 3d
has "bucket set, no archive" "" bucket set rule1 --archive-copies none
has "  in the list" "^rule1 .* 2 +- " bucket list
has "bucket set, back to any" "" bucket set rule1 --copies 2
has "bucket for copies" "" bucket create cps
has "clone, dry run" "would have copied 0 files" clone -n demo: cps:new
has "clone" "^copied 0 files .* 0 folders" clone demo: cps:new --chown 33:34 --exclude .git --exclude "*.log"
has "  is there" "^cps +2 +2 +- +none +- +1.0 MiB +1 " bucket list
has "clone again, verbose" "^copied 0 files" clone -v --delete --all demo: cps:new
no "clone, into itself" "in the other" clone cps: cps:new/x
no "clone, no such folder" "isn't there" clone cps:none cps:x
no "clone, one name" "missing required argument: to" clone cps:
no "clone, wrong pattern" "without its \\]" clone demo: cps: --exclude "[a"
no "clone, no such file of patterns" "exclude-from" clone demo: cps: --exclude-from /nowhere
no "clone, no such user" "chown" clone demo: cps: --chown nobody-like-this
no "promote, no rule" "no rule for archiving" promote demo:
has "clone, two colons" "^copied 0 files" clone demo:: cps::new
no "clone, no colon is a path here" "use BUCKET:PATH" clone demo cps/new
no "clone, not a mount" "BUCKET:PATH" clone /tmp cps:
has "snapshot create" "^demo:.snapshots/20" snapshot create demo
has "snapshot create, named and for a time" "^demo:.snapshots/before$" snapshot create demo before --keep 30d
no "snapshot create, locked without a time" "needs --keep" snapshot create demo x --lock
has "snapshot create, locked" "^cps:.snapshots/held$" snapshot create cps held --keep 15s --lock
no "snapshot delete, locked" "locked until" snapshot delete cps held --yes
has "  is shown" "^held .*, locked " snapshot list cps
no "snapshot create, again" "has a snapshot before" snapshot create demo before
no "snapshot create, no time" "isn't a time" snapshot create demo x --keep soon
has "snapshot list" "^before +20.* 20" snapshot list demo
has "  that stays" "^20.* deleted +0 " snapshot list demo
has "snapshot schedule" "^demo: hourly=2d daily=30d in .snapshots$" snapshot schedule demo 1d=30d hourly=2d
i=0; until "$s" snapshot list demo | grep -Eq "^20[^ ]*_[0-9]{4} "; do i=$((i + 1)); [ $i -lt 20 ] || break; sleep 1; done
has "  makes the first one at once" "^20[^ ]*_[0-9]{4} " snapshot list demo
has "  is shown" "^demo +hourly=2d daily=30d +3 " snapshot list
has "  and with the bucket" "^demo .* hourly=2d daily=30d" bucket list
no "snapshot schedule, gone before the next" "gone before the next" snapshot schedule demo 1d=2h
no "snapshot schedule, no rule" "how often" snapshot schedule demo daily
has "snapshot schedule, folder" "in .old$" snapshot schedule demo --folder .old
no "snapshot schedule, a folder that is seen" "begin with a dot" snapshot schedule demo --folder old
has "snapshot schedule, locked" "^demo: daily=30d,lock in .old$" snapshot schedule demo daily=30d,lock
has "snapshot schedule none" "none in .old" snapshot schedule demo none
has "clone out of a snapshot" "^copied" clone demo:.old/before cps:back
no "clone into a snapshot" "read-only" clone cps:new demo:.old/before/x
no "bucket delete, with snapshots" "." bucket delete demo
if out=$(echo n | "$s" snapshot delete demo before 2>&1); then fail "snapshot delete, not confirmed"; else ok "snapshot delete, not confirmed"; fi
has "snapshot delete" "" snapshot delete demo before --yes
out=$("$s" snapshot list demo); case $out in *before*) fail "  is gone" ;; *) ok "  is gone" ;; esac

to="--to-masters m1=$m --to-key-file $tmp/dev/admin.key"
has "send" "^all compared: 0 files" send $to demo: cps:sent --keep 7d
has "  again" "^what changed: 0 files" send $to demo: cps:sent
has "  a snapshot there" "^send_20.* 20" snapshot list cps
has "  and here until the next" "^send_20.* the next send" snapshot list demo
no "send, over something else" "replace" send $to demo: cps:
no "send, no such bucket" "destination" send $to demo: nope:x
no "send, nowhere" "to-masters" send demo: cps:x
no "send, a path here" "BUCKET:PATH" send $to /tmp cps:x

from="--from-masters m1=$m --from-key-file $tmp/reader.token"
has "a user who can only read" "" user create reader --mount cps:ro
has "  their token" "" user token reader --out "$tmp/reader.token"
has "  a snapshot to receive" "^cps:.snapshots/good$" snapshot create cps good
has "receive" "^all compared: 0 files.* received.* from snapshot good$" receive $from cps:sent demo:back --snapshot latest --keep 7d
has "  the same again" "^demo:back already has this snapshot.*--all$" receive $from cps:sent demo:back --snapshot good
no "receive, into something else" "replace" receive $from cps: demo: --snapshot good
no "receive, no such snapshot" "none with the name nope" receive $from cps:sent demo:back --snapshot nope
no "receive, a new snapshot with that token" "can be used with --snapshot" receive $from cps:sent demo:back
no "receive, a bucket it can't read" "source" receive $from demo: cps:x --snapshot latest
has "receive, with the key of an admin" "^what changed: 0 files" receive --from-masters m1=$m --from-key-file $tmp/dev/admin.key cps:sent demo:back
no "receive, from nowhere" "from-masters" receive cps: demo:x
has "  the snapshot isn't needed any more" "" snapshot delete cps good --yes
has "  nor is the user" "" user delete reader

has "bucket delete" "" bucket delete one
no "bucket delete, again" "." bucket delete one

has "user create" "^secret key" user create anna --uid 1000 --gid 1000,50 --s3 "*,two:ro,demo:ro" --mount "*,two:ro,demo:ro" 
has "  has its rights" "^anna .* 1000:1000,50 +- +- +- +\*, two:ro, demo:ro +\*, two" user list
head -c 30 /dev/urandom | base64 >"$tmp/secret"
has "user access, the ids stay" "" user access anna --s3 two:ro --mount two:ro
has "  as they were" "^anna .* 1000:1000,50 +- +- +- +two" user list
no "user access, groups alone" "needs a uid" user access anna --s3 two:ro --mount two:ro --uid 0 --gid 5
has "user access, no ids" "" user access anna --s3 two:ro --mount two:ro --uid 0
has "  are gone" "^anna +[A-Z0-9]+ +- +- +- +- +two" user list
no "user access, no number" "must be a number" user access anna --uid anna
has "user create, own key and secret" "^access key +SENNITCLITEST" user create ben --admin --key SENNITCLITEST --secret-file "$tmp/secret"
if echo "$out" | grep -q secret; then fail "  doesn't show the secret"; else ok "  doesn't show the secret"; fi
has "  is an admin" "^ben +SENNITCLITEST .* all +all" user list
: >"$tmp/empty"
no "user create, empty secret" "is empty" user create carl --secret-file "$tmp/empty"
has "user access" "" user access SENNITCLITEST --s3 two:ro --mount two:ro
has "  mounts only, no S3" "^access key" user create cat --mount two
no "  no S3 key for that" "no access over S3" user secret cat
has "  S3 later, with the secret" "^secret key" user access cat --s3 two
has "  another secret" "^secret key" user secret cat
has "  replaces all rights" "^ben +SENNITCLITEST +- +- +- +- +two:ro +two:ro$" user list
no "user access, unknown" "there is no user" user access NOBODY --admin
echo "a password for this" >"$tmp/password"
has "user access, by name and with the web UI" "" user access ben --s3 two:ro --mount two:ro --ui read --password-file "$tmp/password"
no "  nothing but read and write" "must be read, write or none" user access ben --ui all
no "user password, without web UI access" "no access to the web UI" user password anna
has "user password, made up" "^web UI password +[a-z2-7]{20}" user password ben
has "user token" "is in $tmp/ben.token" user token ben --out "$tmp/ben.token"
has "  is listed" "^ben .* read +- +mount +two" user list
no "  never over a file" "exists" user token ben --out "$tmp/ben.token"
has "  with control" "" user access ben --s3 two:ro --mount two:ro --ui read --control
has "  shown" "^sennit-token-1\." user token ben --out -
has "  has it" "^ben .* read +- +control +two" user list
has "  control taken away" "" user access ben --s3 two:ro --mount two:ro --ui read
has "  ends that token" "^ben .* read +- +- +two" user list
has "  a new one" "^sennit-token-1\." user token ben --out -
has "  revoked" "" user token ben --revoke
has "  and gone" "^ben .* read +- +- +two" user list
has "user delete" "" user delete SENNITCLITEST
out=$("$s" user list); case $out in *SENNITCLITEST*) fail "  is gone" ;; *) ok "  is gone" ;; esac

has "key create" "The key phone is in" key create phone --role mount --bucket two --bucket demo:ro --out "$tmp/phone.key"
has "key list" "^phone +mount +two, demo:ro " key list
no "key create, the name is taken" "a key named phone" key create phone --role mount --out "$tmp/phone2.key"
no "key create, the file is there" "exists" key create phone3 --role mount --out "$tmp/phone.key"
no "key create, no role" "role" key create phone3 --out "$tmp/phone3.key"
no "key create, no such role" "no role" key create phone3 --role master --out "$tmp/phone3.key"
no "key create, a bucket for a chunk server" "only keys for" key create c9 --role chunks --bucket two --out "$tmp/phone3.key"
no "key create, a wrong bucket" "NAME:ro" key create phone3 --role mount --bucket two:x --out "$tmp/phone3.key"
if [ -e "$tmp/phone3.key" ]; then fail "  leaves no file"; else ok "  leaves no file"; fi
has "key create, shown" "PRIVATE KEY" key create shown --role s3 --role nfs --out -
has "  for several parts" "^shown +s3,nfs +all " key list
has "a limited key shows its buckets" "^two " bucket list --key-file "$tmp/phone.key"
if echo "$out" | grep -q "^cps"; then fail "  and no other"; else ok "  and no other"; fi
no "  and makes no key" "may not ask" key create x --role admin --out "$tmp/x.key" --key-file "$tmp/phone.key"
no "key allow, nothing said" "give --bucket or --all-buckets" key allow phone
has "key allow" "" key allow phone --bucket cps:ro
has "  takes the place of the rest" "^phone +mount +cps:ro " key list
has "key allow --all-buckets" "" key allow phone --all-buckets
has "key revoke" "" key revoke phone
no "  is refused" "revoked" bucket list --key-file "$tmp/phone.key"
no "key revoke, again" "no key is named" key revoke phone
no "unknown command of key" "." key lst

has "server list" "^c3 .* up " server list
if out=$(echo n | "$s" server drain c3 2>&1); then fail "server drain, not confirmed"; else case $out in *"ALL of c3 "*"nothing was changed"*) ok "server drain, not confirmed" ;; *) fail "server drain, not confirmed" ;; esac; fi
no "server drain, nobody to ask" "nothing was changed" server drain c3 </dev/null
no "server drain, no such server" "no chunk server" server drain c9 --yes
no "server drain, no such disk" "it has: /" server drain c3 /nowhere --yes
out=$("$s" server list); case $out in *draining*) fail "  isn't draining yet" ;; *) ok "  isn't draining yet" ;; esac
disk=$("$s" server list | grep -Eo "/[^ ]*/c3/[^ ]*" | head -1)
if out=$(echo y | "$s" server drain c3 "$disk" 2>&1); then ok "server drain, one disk, confirmed"; else fail "server drain, one disk, confirmed"; fi
has "  is draining" "draining c3 $disk" status
has "  undrain" "" server undrain c3 "$disk"
has "server balance" "" server balance
has "server balance --stop" "" server balance --stop
has "server drain --yes" "" server drain c3 --yes
has "  is draining" "^c3 .*draining" server list
has "server undrain" "" server undrain c3
out=$("$s" server list); case $out in *draining*) fail "  isn't draining" ;; *) ok "  isn't draining" ;; esac
no "server forget, no name" "missing required argument" server forget
no "server forget, one that is up" "." server forget c3
c3=$(pgrep -f "run --config $tmp/dev/c3.toml"); kill -STOP $c3
i=0; until "$s" server list | grep -Eq "^c3 .*DOWN" || [ $i -ge 60 ]; do i=$((i + 1)); sleep 1; done
has "server forget, one that is down" "" server forget c3
out=$("$s" server list); case $out in *c3*) fail "  is gone" ;; *) ok "  is gone" ;; esac
kill -CONT $c3

# A cluster that is there takes on other times. Stopped first, as dev ends when
# one of its processes does.
kill $dev; wait $dev || true; dev=
for t in 7m 7m; do
  : >"$tmp/again"
  for n in 1 2 3; do "$s" run --config "$tmp/dev/m$n.toml" --master-unused-time $t >>"$tmp/again" 2>&1 & dev="$dev $!"; done
  if has "masters with --master-unused-time $t" active status; then sleep 1; fi
  echo "$(grep -c 'how long things are kept was changed' "$tmp/again" || true)" >>"$tmp/changed"
  kill $dev; wait $dev || true; dev=
done
out=$(tr '\n' ' ' <"$tmp/changed"); if [ "$out" = "1 0 " ]; then ok "  is changed once"; else fail "  is changed once"; fi
no "leftover_wait below ticket_time" "leftover_wait" run --config "$c" --master-ticket-time 25h
no "meta cache, max below min" "meta_cache_max_mb" run --config "$tmp/dev/nfs-1.toml" --nfs-meta-cache-max-mb 100
exit $bad
