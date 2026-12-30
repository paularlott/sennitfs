#!/bin/sh
# Breaks the rules of working on changes ahead, and of the records kept in
# memory, one at a time and sees whether the tests notice. All at once, each in
# a copy of the source.
#   test/mutate-ahead.sh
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
	out=$(cd "$d" && go test -timeout 100s ./internal/meta ./internal/mlog -run "${only:-.}" 2>&1) && { echo "MISSED  $1"; return; }
	if echo "$out" | grep -q "test timed out"; then echo "caught  $1: it never ends"; return; fi
	if echo "$out" | grep -aqE -- "--- FAIL|^panic:"; then echo "caught  $1: $(echo "$out" | grep -aoE -- '--- FAIL: [A-Za-z]*|^panic: .{0,60}' | sort -u | tr '\n' ' ')"; else echo "BROKEN  $1"; echo "$out" | tail -3; fi
}
one other-epoch meta/state.go 'p.Index == e.Index && p.Epoch == e.Epoch' 'p.Index == e.Index' &
one seen-early meta/state.go '	s.ahead, err = s.work(entries)' '	s.ahead, err = s.work(entries)
	s.recent.applied(s.ahead.changed)' &
one after-restore meta/state.go '	s.ahead, s.recent = nil, recent{}' '	s.ahead = nil' &
wait
one same-batch meta/recent.go 'v, asked = t.before[string(k)]' 'v, asked = nil, false' &
one not-taken-in meta/state.go '	s.recent.applied(w.changed)' '' &
one servers-old meta/recent.go '			r.servers = nil' '' &
one servers-batch meta/recent.go '	return ok
}' '	return ok && false
}' &
wait
one uncounted mlog/loops.go 'if worked := n.ahead - from + 1; worked <= uint64(len(entries)) {' 'if worked := n.ahead - from + 1; true {' &
wait
