#!/bin/sh
# Breaks one safety rule of the log at a time, in a copy, and expects the
# simulation to notice. A line saying MISSED means the test is blind to it.
cd "$(dirname "$0")/.." || exit 1
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
want=$1
# The build failing would look like a rule being noticed.
go vet ./internal/mlog && go test -run 'Rec|Earl|Prom|Stop' ./internal/mlog >/dev/null || { echo "BROKEN  the tests fail as they are"; exit 1; }
one() { # name file old new
  [ -z "$want" ] || [ "$want" = "$1" ] || return 0
  python3 - "$tmp/$1" "internal/mlog/$2" "$3" "$4" <<'P' || { echo "BROKEN  $1: pattern not found"; return; }
import sys,json,os
d,f,a,b=sys.argv[1:]
s=open(f).read()
if s.count(a)<1: sys.exit(1)
open(d+'.go','w').write(s.replace(a,b,1))
json.dump({"Replace":{os.path.abspath(f):d+'.go'}},open(d+'.json','w'))
P
  if go test -overlay "$tmp/$1.json" ./internal/mlog -timeout 90s -run . -sim.runs "${RUNS:-800}" >"$tmp/$1.out" 2>&1
  then echo "MISSED  $1"
  elif ! grep -q -- '--- FAIL' "$tmp/$1.out" || grep -qE 'build failed|setup failed|timed out' "$tmp/$1.out"; then
    echo "BROKEN  $1: didn't build, or didn't end"; 
  else echo "caught  $1: $(grep -m1 -oE 'LOST[^,]*|missed[^,]*|applied as|panic: [a-z ]*|contradicts|settle|Test[A-Za-z]* ' "$tmp/$1.out")"; fi
}
one no-copy active.go 'if best.Less(p.resp.Last)' 'if false && best.Less(p.resp.Last)' &
one old-epoch-commit active.go '!ok || e != t.epoch {
		return' '!ok || e == 0 {
		return' &
one trust-empty-disk node.go 'hs.Recovering = true
' 'hs.Recovering = false
' &
wait
one accept-old-epoch handlers.go 'if r.Epoch < promised {' 'if false {' &
one no-read-check active.go 'if err := n.confirm(ctx, t); err != nil {' 'if err := error(nil); err != nil {' &
one ignore-witness loops.go 'if a.Known && (promised' 'if false && a.Known && (promised' &
wait
one recover-from-any loops.go 'if len(answers) < len(n.peers) {' 'if len(answers) < 1 {' &
one one-round loops.go 'settled = settled && n.forgot[peer]' '_ = n.forgot[peer]' &
one no-revalidate active.go 'if !r.OK || r.Promised != t.epoch {' 'if !r.OK && false {' &
wait
one ignore-power-cut node.go 'if hs.Recovering {
' 'if hs.Recovering && !hs.Tail {
' &
one too-many-forgot loops.go 'usable = usable && wiped <=' 'usable = usable && 0*wiped <=' &
wait
