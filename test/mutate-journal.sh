#!/bin/sh
# Takes some minutes. Breaks one rule of files' journals at a time, in a copy, and
# expects the tests to notice. A line saying MISSED means they are blind to it.
#   test/mutate-journal.sh [NAME]
cd "$(dirname "$0")/.." || exit 1
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
want=${1:-}
run() { go test "$@" -count=1 -timeout 100s -run 'Journal|Holes' ./internal/nfs ./internal/journal ./internal/meta ./internal/chunkd; }
run >"$tmp/as-is.out" 2>&1 || { echo "BROKEN  the tests fail as they are"; grep -E '^ *--- FAIL|_test.go|^panic' "$tmp/as-is.out" | head -20; exit 1; }
one() { # name file old new
  [ -z "$want" ] || [ "$want" = "$1" ] || return 0
  python3 - "$tmp/$1" "internal/$2" "$3" "$4" <<'P' || { echo "BROKEN  $1: pattern not found"; return; }
import sys,json,os
d,f,a,b=sys.argv[1:]
s=open(f).read()
if s.count(a)!=1: sys.exit(1)
open(d+'.go','w').write(s.replace(a,b))
json.dump({"Replace":{os.path.abspath(f):d+'.go'}},open(d+'.json','w'))
P
  if run -overlay "$tmp/$1.json" >"$tmp/$1.out" 2>&1
  then echo "MISSED  $1"
  elif grep -qE 'build failed|setup failed' "$tmp/$1.out" || ! grep -qE -- '--- FAIL|^panic' "$tmp/$1.out"; then
    echo "BROKEN  $1: didn't build, or didn't end"
  else echo "caught  $1: $(grep -oE -- '--- FAIL: [A-Za-z/0-9]*' "$tmp/$1.out" | cut -c11- | sort -u | head -4 | tr '\n' ' ')"; fi
}
# The masters: who gets to see and change a file that has one.
one read-around meta/journals.go 'panic(journaled{ino})
}

func openJournal' '}

func openJournal' &
one change-around meta/journals.go '	if _, ok := t.journal(ino); ok {
		panic(journaled{ino})
	}' '' &
one save-when-sealed meta/journals.go 'j.Sealed != by.Taker ||' '!j.Sealed && by.Taker ||' &
wait
one session-ends-unsealed meta/sessions.go '	t.sealAll(id)' '' &
one owner-not-told meta/journals.go '	t.held = append(t.held, journalKey(j.Ino))' '' &
wait
one others-keep-it meta/journals.go 't.saveInode(i) // as it is: so all' '_ = i // as it is: so all' &
one owner-keeps-it meta/journals.go 't.saveInode(i) // as it is: the owner' '_ = i // as it is: the owner' &
one upto-forgotten meta/journals.go '		j.Upto = by.Upto
' '' &
one old-taker meta/journals.go '|| by.Taker && j.Upto != by.After' '' &
wait
# Taking one in.
one holders-waited-for meta/queries.go '				if !v.t.taking {' '				if true {' &
one one-is-as-good journal/keeper.go '	if missing != "" {' '	if false {' &
one shortest journal/keeper.go 'f.st.Last > best.Last' 'f.st.Last < best.Last' &
one not-sealed-first journal/keeper.go '	j = sealed' '	j = sealed; j.Upto = 0' &
wait
# The chunk servers.
one adds-after-seal journal/store.go '	was, last := j.live, j.last
	j.live = false' '	was, last := j.live, j.last' &
one gaps journal/store.go 'case n != j.last+1:' 'case false:' &
one dropped-elsewhere journal/store.go 'return ErrUnknown // it may be' 'return nil // it may be' &
one full-disk-ignored journal/store.go 'if s.Room != nil {' 'if false {' &
one drops-too-much journal/store.go 'j.files[1].first <= upto+1' 'j.files[1].first <= upto+100' &
wait
# The mount.
one keeps-what-was-taken nfs/journal.go '	s.trim(f, f.jn.upto)
' '' &
one seal-not-heard client/remember.go '				f(ino, x.Index)
' '' &
one doubt-ignored nfs/journal.go 'f.dirty() && (f.jn.doubt > 0 || !s.c.Leased())' 'false' &
wait
one only-the-new nfs/journal.go '		if uint64(k) >= from {
			l' '		if uint64(k) >= from && x.Off < 0 {
			l' &
one upto-too-early nfs/store.go '		saved = j.Last() // all' '		saved = j.Last() + 1 // all' &
wait
one opened-while-saving nfs/journal.go '	case f.busy <- struct{}{}:
	default:
		return false
	}
	defer func() { <-f.busy }()' '	default:
	}' &
one one-server-is-enough client/journal.go '		err = errors.Join(err, <-errs)' '		_ = errors.Join(err, <-errs)' &
one parts-all-say-upto client/content.go 'by != nil && part[len(part)-1] != idxs[len(idxs)-1]' 'by != nil && false' &
wait
# Holes in a file that has one.
one hole-before-older-writes nfs/holes.go '!ok || len(l) > 0 ||' '!ok || len(l) < 0 ||' &
one hole-without-the-journal nfs/holes.go 'ctx = j.By(ctx, 0)' '_ = j' &
wait
one hole-after-the-lock nfs/holes.go 's.epoch != epoch {' 'false {' &
one zeros-forgotten nfs/holes.go 'ok && len(l) == 0' 'ok && len(l) >= 0' &
wait
