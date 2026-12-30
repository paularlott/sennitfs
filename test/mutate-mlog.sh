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
one trust-empty-disk node.go 'hs = HardState{Recovering: true,' 'hs = HardState{Recovering: false,' &
wait
one accept-old-epoch handlers.go 'if r.Epoch < promised {' 'if false {' &
one no-read-check active.go 'if err := n.confirm(ctx, t); err != nil {' 'if err := error(nil); err != nil {' &
one ignore-witness loops.go 'if a.Known && (promised' 'if false && a.Known && (promised' &
wait
one recover-from-any loops.go 'if a == nil {
			n.forgot = nil' 'if a == nil {
			if !empty {
				continue
			}
			n.forgot = nil' &
one one-round loops.go 'settled = settled && n.forgot[m.Number]' '_ = n.forgot[m.Number]' &
one no-revalidate active.go 'if !r.OK || r.Promised != t.epoch {' 'if !r.OK && false {' &
wait
one ignore-power-cut node.go 'if hs.Recovering {
' 'if hs.Recovering && !hs.Tail {
' &
one too-many-forgot loops.go 'usable = usable && c <' 'usable = usable && 0*c <' &
wait
# The set of masters.
one new-majority-not-needed sets.go 'slices.Clone(n.sets[l-2:])' 'slices.Clone(n.sets[l-2:l-1])' &
one old-majority-not-needed sets.go 'slices.Clone(n.sets[l-2:])' 'slices.Clone(n.sets[l-1:])' &
one two-changes-at-once active.go 'if len(k) > 1 {' 'if false {' &
wait
one uncertain-may-lead sets.go 'for _, s := range k {' 'for _, s := range k[len(k)-1:] {' &
one promises-of-old-set active.go 'if err == nil && !enough(n.known()) {' 'if err == nil && false {' &
one learner-votes handlers.go 'Votes: n.votes()}' 'Votes: true}' &
wait
one recover-from-old-set loops.go 'others := sets.others(' 'others := sets[:1].others(' &
one count-only-old-set loops.go 'for _, x := range sets {
		c := 0' 'for _, x := range sets[:1] {
		c := 0' &
wait
one undone-set sets.go 'x.At.Index > upTo &&' '' &
one number-without-name sets.go 'return ok && m.ID == n.cfg.ID' 'return ok && m.ID != ""' &
one back-with-old-number loops.go 'if hs.Numbered && hs.Number != me.Number {' 'if false {' &
wait
one begun-anew handlers.go '!k.has(h.From.Number) && n.began()' 'false' &
one alone-at-once loops.go '|| len(counted) == 1 && !listened' '' &
one removed-disturbs handlers.go 'return len(k) > 0 && !k.has' 'return false && !k.has' &
wait
one recovered-is-old loops.go ' && hs.Gone.Less(a.You.Last)) {' ') {' &
one done-before-known active.go '_, err := n.submit(ctx, nil)
			return err' 'return nil' &
one own-list-first loops.go 'if len(sets) == 0 && n.founding.Members != nil {' 'if n.founding.Members != nil && (len(sets) == 0 || sets[0].At == Position{}) {
		sets = append(Sets{{Set: n.founding}}, sets[min(1, len(sets)):]...)
	}
	if false {' &
wait
one offered-is-absent loops.go '(!a.Numbered || a.Number > m.Number)' '!a.Numbered' &
one empty-is-lost loops.go '			if a.Known && (promised' '			if last == (Position{}) {
				n.mode = modeRecovering
				return false, nil
			}
			if a.Known && (promised' &
one no-pull loops.go 'if err == nil && target != nil {' 'if false {' &
wait
one waits-to-be-told handlers.go 'n.enter(modeOutside)' 'n.mode, n.target = modeOutside, nil' &
one change-unasked active.go 'err != nil || votes && !r.OK {' 'false && (err != nil || votes && !r.OK) {' &
wait
one abandoned-counts sets.go 'if len(out) > 2 && out[0]' 'if false && out[0]' &
one first-sets-dropped sets.go ' && out[0].At != (Position{}) {' ' {' &
one renumbered-early active.go '	if !there {
' '	if false {
' &
one offer-by-disk handlers.go 'r.Learner != n.life ||' 'false ||' &
one state-unpromised loops.go 'n.promiseLocked(at.Epoch)' 'n.promiseLocked(0)' &
one log-unpromised active.go 'n.promiseLocked(r.Entries[len(r.Entries)-1].Epoch)' 'n.promiseLocked(0)' &
one start-unpromised node.go 'e > hs.Promised {' 'false && e > 0 {' &
wait
