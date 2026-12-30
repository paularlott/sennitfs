#!/bin/sh
# Breaks one rule of starting again from a copy at a time, and expects a test to
# notice. A line saying MISSED means the tests are blind to it.
#   test/mutate-rescue.sh [NAME]
cd "$(dirname "$0")/.." || exit 1
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
want=$1
tests() { go test "$@" -run 'Rescue|History|Simul' ./internal/meta ./internal/mlog ./internal/master; }
tests >/dev/null || { echo "BROKEN  the tests fail as they are"; exit 1; }
one() { # name file old new
  [ -z "$want" ] || [ "$want" = "$1" ] || return 0
  python3 - "$tmp/$1" "$2" "$3" "$4" <<'P' || { echo "BROKEN  $1: pattern not found"; return; }
import sys,json,os
d,f,a,b=sys.argv[1:]
s=open(f).read()
if s.count(a)!=1: sys.exit(1)
open(d+'.go','w').write(s.replace(a,b))
json.dump({"Replace":{os.path.abspath(f):d+'.go'}},open(d+'.json','w'))
P
  if tests -overlay "$tmp/$1.json" >"$tmp/$1.out" 2>&1
  then echo "MISSED  $1"
  elif ! grep -q -- '--- FAIL' "$tmp/$1.out" || grep -qE 'build failed|setup failed|timed out' "$tmp/$1.out"; then
    echo "BROKEN  $1: didn't build, or didn't end"
  else echo "caught  $1: $(grep -m1 -E '_test\.go:[0-9]+: ' "$tmp/$1.out" | cut -c1-160)"; fi
}
one instance internal/meta/rescue.go 'x.Instance = ""' '_ = x'
one keep-unknown internal/master/scan.go 'if rescued > 0 && i.StoredAt' 'if false && i.StoredAt'
one index internal/meta/rescue.go 'Index: s.at.Index + skip}' 'Index: s.at.Index + 1}'
one epoch internal/meta/rescue.go '(s.at.Epoch/64 + skipRounds)' '(s.at.Epoch/64 + 1)'
one sessions internal/meta/rescue.go '[]byte{kSession, kGateway, kAnswer, kLock, kSessLock, kCondemned}' '[]byte{kCondemned}'
one uploads internal/meta/chunks.go '|| ticket < t.info.Rescued' ''
one numbers internal/meta/rescue.go 'i.NextID += skipID' ''
one unused internal/meta/rescue.go 'if !c.Used() {' 'if false {'
one old-masters internal/mlog/history.go 'theirs == history:' 'theirs == history || true:'
one founder internal/mlog/loops.go 'case founder && !others:' 'case founder || founder && others:'
one tail internal/mlog/loops.go 'n.tail, n.target = true, &target
' 'n.mode, n.tail, n.target = modeFollowing, false, nil
'
one stale-claim internal/mlog/handlers.go '&& s.Last() == n.cfg.Founded' ''
one empty-again internal/mlog/loops.go 'case empty && history == "":' 'case empty:'
one layers internal/meta/rescue.go '&& !slices.ContainsFunc(p.Layers, func(l Layer) bool { return lost[l.Hash] })' '&& !(false && slices.Contains([]int{}, 0))'
one alone internal/master/master.go '&& !m.alone.Load()' ''
