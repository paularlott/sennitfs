#!/bin/sh
# Two clusters on this machine: what is sent from one to the other and how much,
# snapshots that nobody can change, and starting again from a copy of the
# metadata, out of a file and from chunk servers. Needs rclone.
#   test/two.sh [send|backup]     without either both, side by side
set -eu
cd "$(dirname "$0")/.."
if [ $# = 0 ]; then
	out=$(mktemp); PORT=18500 test/two.sh backup >"$out" 2>&1 & other=$!
	bad=0; test/two.sh send || bad=1; wait $other || bad=1
	cat "$out"; rm "$out"; exit $bad
fi
tmp=$(mktemp -d); s=$tmp/sennit; A= B= R=
stop() { [ -z "$1" ] || { kill $1 2>/dev/null; wait $1 2>/dev/null || true; }; }
trap 'stop "$A"; stop "$B"; stop "$R"; [ -n "${KEEP:-}" ] || rm -rf "$tmp"' EXIT
go build -o "$s" ./cmd/sennit
unset SENNIT_CONFIG
p=${PORT:-18300}; q=$((p + 100)); bad=0
ok() { echo "ok $1"; }
fail() { echo "FAILED $1: $out"; bad=1; }
has() { w=$1 p_=$2; shift 2; if out=$("$@" 2>&1) && echo "$out" | grep -Eq -- "$p_"; then ok "$w"; else fail "$w"; fi; }
no() { w=$1 p_=$2; shift 2; if out=$("$@" 2>&1); then fail "$w"; elif echo "$out" | grep -Eq -- "$p_"; then ok "$w"; else fail "$w"; fi; }
up() { i=0; until grep -q "SennitFS is running" "$tmp/$1.out"; do i=$((i + 1)); [ $i -lt 60 ] || { cat "$tmp/$1.out"; exit 1; }; sleep 1; done; }

"$s" dev --dir "$tmp/a" --port $p --masters 3 --chunks 3 --disks 1 --s3 1 --nfs 0 >"$tmp/a.out" 2>&1 & A=$!
[ $1 = backup ] || { "$s" dev --dir "$tmp/b" --port $q --masters 3 --chunks 3 --disks 1 --s3 1 --nfs 0 >"$tmp/b.out" 2>&1 & B=$!; up b; }
up a
a() { "$s" "$@" --config "$tmp/a/admin.toml"; }
b() { "$s" "$@" --config "$tmp/b/admin.toml"; }
for x in a b; do
	[ -f "$tmp/$x/s3-user" ] || continue
	port=$p; [ $x = a ] || port=$q
	{ echo "[$x]"; echo "type = s3"; echo "provider = Other"; echo "endpoint = http://127.0.0.1:$((port + 90))"
	  sed -nE 's/^export AWS_ACCESS_KEY_ID=/access_key_id = /p; s/^export AWS_SECRET_ACCESS_KEY=/secret_access_key = /p' "$tmp/$x/s3-user"; } >>"$tmp/rc"
done
rc() { rclone --config "$tmp/rc" --retries 1 --low-level-retries 1 -q "$@"; }
stored() { du -sk "$tmp"/b/c[0-9]* | awk '{n += $1} END {print n}'; }
# grew WHAT MOST COMMAND...: it succeeds, and the other cluster's disks have at most MOST KB more.
grew() { w=$1 most=$2; shift 2; was=$(stored); if out=$("$@" 2>&1); then n=$(($(stored) - was)); if [ $n -le "$most" ]; then ok "$w: $n KB more on its disks. $out"; else fail "$w: $n KB more, not $most"; fi; else fail "$w"; fi; }
equal() { if out=$(rc check "a:$1" "b:$2" --download 2>&1); then ok "  all files are the same"; else fail "  all files are the same"; fi; }

mkdir -p "$tmp/src/photos" "$tmp/src/small"
for i in 1 2 3 4; do head -c 12000000 /dev/urandom >"$tmp/src/photos/$i.jpg"; done
for i in $(seq 200); do echo "file $i" >"$tmp/src/small/$i.txt"; done
a bucket create site >/dev/null
rc copy "$tmp/src" a:site

if [ $1 = send ]; then
b bucket create empty >/dev/null; b bucket create used >/dev/null; b bucket create other >/dev/null

to="--to-config $tmp/b/admin.toml"
echo "-- sending"
has "to an empty bucket" "204 files" a send $to site: empty:
equal site empty
grew "again, with nothing changed" 300 a send $to site: empty:
head -c 12000000 /dev/urandom >"$tmp/src/photos/5.jpg"; echo more >>"$tmp/src/small/7.txt"
rc copy "$tmp/src" a:site; rc deletefile a:site/small/9.txt; rc copyto a:site/photos/1.jpg a:site/photos/one.jpg; rc deletefile a:site/photos/1.jpg
grew "one new, one changed, one deleted, one renamed" 26000 a send $to site: empty:
equal site empty
# A bucket that had most of it already, put there another way.
rc copy "$tmp/src" b:used; rc touch b:used/only-here.txt; rc copy "$tmp/src/small" b:other/small
no "to one with something else in it" "replace" a send $to site: used:
grew "the same with --replace" 1500 a send $to site: used: --replace
equal site used
rc deletefile b:used/photos/2.jpg; echo spoilt | rc rcat b:used/small/20.txt
a send $to site: used: >/dev/null 2>&1 || true
if out=$(rc check a:site b:used 2>&1); then fail "  what was changed there isn't noticed, as the docs say"; else ok "  what was changed there isn't noticed, as the docs say"; fi
grew "  with --all it is put right" 1500 a send $to site: used: --all
equal site used
mkdir -p "$tmp/one"; echo mine >"$tmp/one/mine.txt"; rc copy "$tmp/one" b:other/keep
has "to a folder beside others" "" a send $to site:small other:small --replace
equal site/small other/small
has "  which stay" "mine" rc cat b:other/keep/mine.txt
has "with --keep there is a snapshot" "send_20" sh -c "'$s' send $to site: empty: --keep 7d --config $tmp/a/admin.toml && '$s' snapshot list empty --config $tmp/b/admin.toml"

b bucket create --chunk-size 64KiB fine >/dev/null
# owners BUCKET: each uid:gid that its files have
owners() { rc lsjson -R -M --files-only "b:$1" | grep -oE '"(uid|gid)":"[0-9]+"' | sort | uniq -c | awk '{print $2 "x" $1}' | tr -d '"' | tr '\n' ' '; }
has "to chunks of another size, with another owner" "204 files" a send $to site: fine: --chown 33:34
equal site fine
has "  which all have" "gid:34x204 uid:33x204" owners fine
has "  another owner later sends no content" "^all compared: 0 files.* 0 B read" a send $to site: fine: --chown 35
has "  and is what all have" "uid:35x204" owners fine
echo "-- clone and remove"
a bucket create --chunk-size 64KiB fine >/dev/null
has "a clone in chunks of another size" "204 files" a clone site: fine:
if out=$(rc check a:site a:fine --download 2>&1); then ok "  all files are the same"; else fail "  all files are the same"; fi
has "a folder removed at once" "deleted fine:small" a remove fine:small
has "  is gone" "^0$" sh -c "rclone --config $tmp/rc lsf a:fine | grep -c small || true"
has "  and only that" "5" sh -c "rclone --config $tmp/rc lsf a:fine/photos | grep -c jpg"
no "a whole bucket isn't removed" "whole bucket" a remove fine:
no "nor what isn't there" "isn't there" a remove fine:small

echo "-- snapshots"
a snapshot create site fixed >/dev/null
rc check a:site "a:site/.snapshots/fixed" --download >/dev/null 2>&1 && ok "a snapshot has all" || { out=; fail "a snapshot has all"; }
rc lsf -R --format pst "a:site/.snapshots/fixed" | sort >"$tmp/before"
no "a file in it overwritten" "." sh -c "echo x | rclone --config $tmp/rc --retries 1 --low-level-retries 1 rcat a:site/.snapshots/fixed/small/3.txt"
no "  a new one put in" "." rc copyto "$tmp/one/mine.txt" a:site/.snapshots/fixed/new.txt
no "  one deleted" "." rc deletefile a:site/.snapshots/fixed/small/3.txt
no "  one moved out" "." rc moveto a:site/.snapshots/fixed/small/3.txt a:site/3.txt
no "  one copied over another" "." rc copyto a:site/small/4.txt a:site/.snapshots/fixed/small/3.txt
no "  all of it deleted" "." rc purge a:site/.snapshots/fixed
no "  cloned into" "read-only" a clone site:small site:.snapshots/fixed/more
no "  archived files brought back in it" "." a promote site:.snapshots/fixed
rc delete a:site; rc copy "$tmp/one" a:site
rc lsf -R --format pst "a:site/.snapshots/fixed" | sort >"$tmp/after"
if out=$(diff "$tmp/before" "$tmp/after" 2>&1); then ok "the same after all in the bucket was deleted"; else fail "the same after all in the bucket was deleted"; fi
if out=$(rc check "$tmp/src/photos" a:site/.snapshots/fixed/photos --download --one-way --exclude "1.jpg" 2>&1); then ok "  and so is its content"; else fail "  and so is its content"; fi
has "a folder comes back out of it" "." a clone site:.snapshots/fixed/photos site:photos
no "a bucket with files or snapshots isn't deleted" "not-empty" a bucket delete site

else
echo "-- starting again from a copy of the metadata"
chunks=$(sed -nE 's/^listen *= *"([^"]*)".*/\1/p' "$tmp"/a/c[0-9]*.toml | sort -u | tr '\n' ',' | sed 's/,$//')
has "a copy to a file" "metadata of" a master backup "$tmp/meta.copy" --keep 2
has "  to chunk servers" "metadata of" a master backup --chunk-servers
has "  to both at once" "copy" a master backup "$tmp/meta.copy" --keep 2 --chunk-servers
[ "$(ls "$tmp" | grep -c '^meta.copy')" = 2 ] && ok "  --keep 2 keeps two files" || { out=$(ls "$tmp"); fail "  --keep 2 keeps two files"; }
rc lsf -R --format ps a:site | sort >"$tmp/had"
stop "$A"; A=
for way in file servers; do
	rm -rf "$tmp"/a/m1 "$tmp"/a/m2 "$tmp"/a/m3
	rm -f "$tmp"/a/c[0-9]*/masters.json "$tmp"/a/s[0-9]*/masters.json # for the second rescue, as docs/backup.md says
	for c in "$tmp"/a/c[0-9]*.toml "$tmp"/a/s[0-9]*.toml; do "$s" run --config "$c" >>"$tmp/r.out" 2>&1 & R="$R $!"; done
	sleep 2
	if [ $way = file ]; then from=$tmp/meta.copy; else from="--chunk-servers $chunks"; fi
	has "all masters lost, rescued from $way" "." "$s" master rescue $from --yes --config "$tmp/a/m1.toml"
	"$s" run --config "$tmp/a/m1.toml" >>"$tmp/r.out" 2>&1 & R="$R $!"
	i=0; until rc lsf -R --format ps a:site 2>/dev/null | sort >"$tmp/has"; cmp -s "$tmp/had" "$tmp/has"; do i=$((i + 1)); [ $i -lt 60 ] || break; sleep 1; done
	if out=$(diff "$tmp/had" "$tmp/has" | head -5); [ -z "$out" ]; then ok "  all files are back"; else fail "  all files are back"; fi
	if out=$(rc check "$tmp/src" a:site --download --one-way 2>&1); then ok "  and their content"; else fail "  and their content"; fi
	stop "$R"; R=
done
fi
[ $bad = 0 ] && echo "all ok" || { echo "some failed"; exit 1; }
