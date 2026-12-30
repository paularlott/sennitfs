#!/bin/sh
# Breaks the rules of cloning as a whole one at a time and sees whether the
# tests notice. All at once, each in a copy of the source.
#   test/mutate-clone.sh
cd "$(dirname "$0")/.."
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
one() { # name, file, old, new
	d=$tmp/$1; mkdir "$d"; cp -R go.mod go.sum cmd internal "$d/"
	python3 - "$d/internal/$2" "$3" "$4" <<'P' || { echo "BROKEN  $1: pattern not found"; return; }
import sys
p, a, b = sys.argv[1:]
s = open(p).read()
if s.count(a) != 1: sys.exit(1)
open(p, "w").write(s.replace(a, b))
P
	out=$(cd "$d" && go test -timeout 100s ./internal/tree ./internal/clienttest -run 'Whole|HoldClone|Apart' 2>&1) && { echo "MISSED  $1"; return; }
	if echo "$out" | grep -q "test timed out"; then echo "caught  $1: it never ends"; return; fi
	if echo "$out" | grep -q -- "--- FAIL"; then echo "caught  $1: $(echo "$out" | grep -o -- '--- FAIL: [A-Za-z]*' | sort -u | cut -c11- | tr '\n' ' ')"; else echo "BROKEN  $1"; echo "$out" | tail -3; fi
}
one others-change meta/like.go 'in := func(dir uint64) uint64 {' 'in := func(dir uint64) uint64 { return 0' &
one above-forgotten meta/like.go '			d = i.Parent
		}
		return 0
	}
	// What' '			d = min(0, i.Parent)
		}
		return 0
	}
	// What' &
one second-name meta/like.go 'if hit == 0 && i.Links > 0 {' 'if false {' &
wait
one seen-unfilled meta/store.go '	t.open(parent)
' '' &
one empty-unfilled meta/store.go '	t.open(ino)
' '' &
one listed-unfilled meta/query.go '	v.t.open(ino)
' '' &
wait
one order-of-clones meta/like.go 'if _, ok := t.like(l.From); ok || t.filled[l.From] {' 'if false {' &
one refusal-kept meta/apply.go 'if err.Code == Unfilled { // it is to be done again' 'if false {' &
one held-not-told watch/hold.go 'if c.Op == "clone" {' 'if false {' &
wait
one filled-is-empty meta/like.go '!ok && !t.filled[l.From] {' '!ok {' &
one content-of-second-go meta/like.go 'for n := (from.Size + cs - 1) / cs; l.Idx < n; l.Idx++ {
				if pieces == 0 {
					return false' 'for n := (from.Size + cs - 1) / cs; l.Idx < n; l.Idx++ {
				if pieces == 0 {
					return true' &
one not-forgotten meta/like.go '	t.held = append(t.held, key(kHeld, be8(to.Ino)))' '	_ = 0' &
wait
