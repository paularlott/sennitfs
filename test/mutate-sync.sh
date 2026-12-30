#!/bin/sh
# Breaks one rule at a time of the locks that a mount keeps, and of the small
# changes that the masters have themselves, in a copy, and
# expects the tests of packages clienttest and meta to notice. A line saying MISSED means
# they are blind to it. Takes about three minutes.
#   test/mutate-sync.sh [NAME]
cd "$(dirname "$0")/.." || exit 1
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
want=${1:-}
run() { go test "$@" -count=1 -timeout 100s -run 'Kept|GiveLocks|Carried' ./internal/clienttest ./internal/meta; }
run >"$tmp/as-is.out" 2>&1 || { echo "BROKEN  the tests fail as they are"; grep -m5 -- '--- FAIL\|_test.go' "$tmp/as-is.out"; exit 1; }
one() { # name file old new
  [ -z "$want" ] || [ "$want" = "$1" ] || return 0
  python3 - "$tmp/$1" "internal/$2" "$3" "$4" <<'P' || { echo "BROKEN  $1: pattern not found"; return; }
import sys,json,os
d,f,a,b=sys.argv[1:]
s=open(f).read()
if s.count(a)<1: sys.exit(1)
open(d+'.go','w').write(s.replace(a,b))
json.dump({"Replace":{os.path.abspath(f):d+'.go'}},open(d+'.json','w'))
P
  if run -overlay "$tmp/$1.json" >"$tmp/$1.out" 2>&1
  then echo "MISSED  $1"
  elif ! grep -q -- '--- FAIL' "$tmp/$1.out" || grep -qE 'build failed|setup failed' "$tmp/$1.out"; then
    echo "BROKEN  $1: didn't build, or didn't end"
  else echo "caught  $1: $(grep -m1 -oE '^--- FAIL: [A-Za-z]*' "$tmp/$1.out" | cut -c11-)"; fi
}
K=client/keeplocks.go
one given-without-lease $K 'return f.session != 0 && m.good() && f.id == m.id' 'return f.session != 0' &
one end-of-session-untold meta/sessions.go '			t.held = append(t.held, key(kLock, be8(ino)))
' '' &
one end-of-session-unheard $K 'f.id, f.doubt = 0, true // asking' '_ = f.id // asking' &
one others-unaware watch/hold.go 'if c.Op == "lock" {' 'if false {' &
wait
one test-unaware watch/locks.go 'if q.Name != "test-lock" {' 'if true {' &
one given-back-unsaved $K 'if b := m.c.cfg.BeforeGive; b != nil {' 'if b := m.c.cfg.BeforeGive; false {' &
one given-back-without-locks $K 'Kept: since, Locks: locks}' 'Kept: since, Locks: locks[:0]}' &
one kept-despite-others meta/sessions.go 'if r.Keep && !slices.ContainsFunc(locks, func(l Lock) bool { return l.Session != t.sess }) {' 'if r.Keep {' &
wait
one unknown-answer-ignored $K '|| errors.As(err, &u)' '&& errors.As(err, &u)' &
one kept-from-ended-session $K 'if x.sess <= m.keep.ended {' 'if false {' &
one idle-with-locks $K 'f.session != 0 && len(f.locks) == 0 && now' 'f.session != 0 && now' &
one any-kept-given meta/sessions.go 'since != r.Kept || since == 0' 'r.Kept == 0 || since == 0' &
wait
M=meta/carried.go
one carried-on-too-few $M 'c.Carried >= u.writes && ' '' &
one carried-unchecked-record $M '		u.missing = append(u.missing, c.Hash)
' '' &
one carried-any-size $M ' || len(d) != int(c.Size)' '' &
one carried-dropped-early $M 'return ok && !t.enough(' 'return ok && false && !t.enough(' &
wait
one carried-left-behind meta/chunks.go 'if c.Carried > 0 && !c.Used() {' 'if false {' &
wait
