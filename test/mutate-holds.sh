#!/bin/sh
# Takes about ten minutes. Breaks one rule of the metadata cache and of held folders at a time, in a
# copy, and expects the tests of package clienttest to notice. A line saying
# MISSED means they are blind to it.
#   test/mutate-holds.sh [NAME]
cd "$(dirname "$0")/.." || exit 1
tmp=$(mktemp -d); trap 'rm -rf "$tmp"' EXIT
want=${1:-}
go vet ./internal/watch ./internal/client ./internal/clienttest && go test -count=1 -timeout 100s -run 'Hold|Remembering' ./internal/clienttest >"$tmp/as-is.out" 2>&1 || { echo "BROKEN  the tests fail as they are"; grep -E '^ *--- FAIL|_test.go|^panic' "$tmp/as-is.out" | head -20; exit 1; }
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
  if go test -overlay "$tmp/$1.json" -count=1 -timeout 100s -run 'Hold|Remembering' ./internal/clienttest >"$tmp/$1.out" 2>&1
  then echo "MISSED  $1"
  elif ! grep -q -- '--- FAIL' "$tmp/$1.out" || grep -qE 'build failed|setup failed' "$tmp/$1.out"; then
    echo "BROKEN  $1: didn't build, or didn't end"
  else echo "caught  $1: $(grep -m1 -oE '^--- FAIL: [A-Za-z]*' "$tmp/$1.out" | cut -c11-)"; fi
}
# Who asks for what another holds doesn't wait for it.
one query-no-recall watch/hold.go 'h.recall(ctx, dirs, who); err' 'h.recall(ctx, nil, who); err' &
one command-no-recall watch/hold.go 'had, err := h.recall(ctx, dirs, who)
' 'had, err := h.recall(ctx, nil, who)
' &
one give-back-unsaved client/draftdirs.go 'm.settleDir(m.c.ctx, dir) != nil; try++' 'false; try++' &
one draft-without-lease client/holding.go 'x == nil || x.giving || !m.good()' 'x == nil || x.giving' &
wait
one draft-while-giving client/holding.go 'x == nil || x.giving || !m.good()' 'x == nil || !m.good()' &
# Others go on with what they knew of the folder.
one hold-not-told meta/apply.go 't.held = append(t.held, key(kHeld, be8(i.Ino)))' '_ = t.held' &
one no-wait-for-changes watch/hold.go 'n <= before && by != who' 'false && n <= before && by != who' &
wait
one claims-any-time watch/hub.go 'came < h.began+Over && h.add' 'h.add' &
# A folder's attributes that wait.
one old-time-kept client/dirattrs.go 'p.a.Mtime = nil' '_ = p.a.Mtime' &
one attributes-not-given client/draftdirs.go 'm.settleDir(m.c.ctx, dir) != nil; try++' 'm.settleDrafts(m.c.ctx, dir) != nil; try++' &
one touched-forgotten client/holding.go 'now, most := watch.Now(), holdIdle
' 'now, most := watch.Now(), holdIdle
	if len(m.holds.touched) > 10_000 { clear(m.holds.touched) }
' &
one time-before-files client/dirattrs.go 'if err == nil && a.Mtime != nil { // what' 'if false { // what' &
wait
# Folders that are made here first.
one file-before-folder client/holding.go 'if err := m.placed(ctx, d.Parent); err != nil {' 'if err := error(nil); err != nil {' &
one folder-before-above client/draftdirs.go 'err := m.placed(ctx, d.Parent)' 'err := error(nil)' &
one half-a-folder-seen client/draftdirs.go 'late[ino] = true' '_ = late[ino]' &
one folder-changed-late client/dirattrs.go 'd != nil && !h.tried[ino] && p == nil' 'd != nil && p == nil' &
wait
one folder-not-synced client/holding.go '	if err := m.placed(ctx, dir); err != nil {
		return err
	}
' '' &
one folder-any-time client/holding.go 'return 0, m.good() && m.holds.names[dir][name] == 0' 'return 0, m.good()' &
wait
# What is removed here first.
one gone-any-version client/removing.go '		x.r.Version = i.Version
' '' &
one gone-with-content client/removing.go 'if x.ino != 0 && h.gone.names[e.ino][n] == nil {' 'if x.ino != 0 && n == "" {' &
one given-back-before-gone client/holding.go '	if err := m.sent(ctx, x); err != nil {
		return err
	}
' '	_ = x
' &
one gone-name-reused client/holding.go ' || m.holds.gone.names[dir][name] != nil {' ' {' &
wait
one own-write-keeps client/removing.go 'x.r.Version, own = i.Version, true' '_ = own' &
one others-taken-for-own client/removing.go 'err == nil && d != nil && d.tag == x.tag && m.good()' 'err == nil || d != nil' &
one gone-seen client/remember.go '	if m.holds.gone.names[dir][name] != nil {' '	if false {' &
wait
# Files that are saved in steps, or may have been.
one large-seen-early client/holding.go 'if err == nil && rest && (' 'if m.mu.Lock(); err == nil && rest { m.dropDraft(d) }; m.mu.Unlock()
	if err == nil && rest && (' &
one retry-forgets client/holding.go 'm.holds.tried[ino] = true' '_ = m.holds.tried[ino]' &
# Files that replace others.
one replaces-any meta/apply.go 'if r.Replace == 0 || old.Ino != r.Replace ||' 'if r.Replace == 0 ||' &
one renamed-over-any meta/apply.go 'case r.Only != 0 && old.Ino != r.Only:' 'case false:' &
one replaced-too-early client/holding.go 'if rest && old != 0 {' 'if false {' &
one replaced-comes-back client/holding.go 'if m.holds.tried[ino] || m.holds.replaces[ino] != 0 {' 'if m.holds.tried[ino] {' &
wait
one renamed-comes-back client/holding.go '|| m.holds.tried[ino] || m.holds.replaces[ino] != 0 {' '|| m.holds.tried[ino] {' &
one folder-replaced client/holding.go 'return e.ino, k != nil && k.i.Kind == meta.File' 'return e.ino, k != nil' &
one replaced-in-parts client/holding.go 'rest := end > 32*int64(cs) || again
	aside' 'rest := end > 32*int64(cs) || again && old == 0
	aside' &
wait
one run-goes-on client/holding.go '		h.run, h.gone.run = 0, 0
' '' &
one run-at-once client/holding.go 'h.run < holdRun ||' '' &
wait
# Listing from memory.
one list-without-lease client/remember.go '|| m.holds.waits(dir) || !m.good() ||' '|| len(m.holds.names[dir]) > 0 ||' &
one list-of-part client/remember.go 'f == nil || !f.whole || len(f.names) > listMost' 'f == nil || len(f.names) > listMost' &
# Requests that are on their way when another master takes over.
one old-number-kept client/client.go 'cmd.Watcher, cmd.Hold = who, 0' 'cmd.Hold = 0' &
one attempt-goes-on client/remember.go 'stop := context.AfterFunc(all, cancel)' 'stop := context.AfterFunc(all, func() {})' &
wait
# (That late answers aren't kept, and that a repeated request holds nothing, is
# checked twice in the code, so breaking one check shows nothing.)
one linked-replaced client/holding.go ' && k.i.Links == 0' '' &
one held-files-kept client/remember.go 'return k.at < max(' 'return false && k.at < max(' &
wait
