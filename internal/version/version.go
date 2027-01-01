// Package version says which version of SennitFS this is, and which others it
// works with: the one before and the one after, by the second number. So a
// cluster gets a new version one machine at a time, while it is used.
//
// What that asks of a change:
//   - What the parts say to each other may only be added to, so that who doesn't
//     know the addition can do without. What is taken out goes one version after
//     nobody uses it any more.
//   - What is stored by the version before can be read.
//   - Commands in the masters' log that the version before doesn't know, or would
//     carry out in another way, may only be given once the cluster is at the
//     Level of this one: see meta.Info.
package version

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Version is raised in its second number, or the first, when anything changes in
// what is stored or in what the parts say to each other, and else in the third.
// It is a variable for test/upgrade.sh, which builds a next one.
var Version = "0.11.1"

// first is the oldest second number that works with others. What those before
// stored can't be read.
const first = 8

func parse(v string) (n [3]int, ok bool) {
	l := strings.Split(v, ".")
	if len(l) != len(n) {
		return n, false
	}
	for i, x := range l {
		k, err := strconv.Atoi(x)
		if err != nil || k < 0 {
			return n, false
		}
		n[i] = k
	}
	return n, true
}

// Level is the second number of this version.
func Level() int { return Of(Version) }

// Of is the second number of a version, or 0.
func Of(v string) int {
	n, _ := parse(v)
	return n[1]
}

// Works says whether this version works with another.
func Works(other string) bool { return works(Version, other) }

func works(a, b string) bool {
	x, ok := parse(a)
	y, ok2 := parse(b)
	if !ok || !ok2 || x[0] != y[0] {
		return false
	}
	d := x[1] - y[1]
	return d == 0 || min(x[1], y[1]) >= first && (d == 1 || d == -1)
}

// Reads returns an error if what another version stored can't be used by this one.
func Reads(other string) error { return reads(Version, other) }

func reads(mine, other string) error {
	y, _ := parse(mine)
	switch x, ok := parse(other); {
	case !ok:
		return fmt.Errorf("%q is no version", other)
	case x[0] > y[0] || x[0] == y[0] && x[1] > y[1]:
		return fmt.Errorf("it is of SennitFS %s, and this is %s: going back isn't possible", other, mine)
	case x[0] == y[0] && x[1] < first && y[1] >= first:
		return fmt.Errorf("it is of SennitFS %s, and this is %s, which can't read that: it needs an empty folder and a new cluster", other, mine)
	case x[0] == y[0] && x[1] < y[1]-1 && y[1] > first:
		return fmt.Errorf("it is of SennitFS %s, and this is %s: no version can be left out, so go on with %d.%d first", other, mine, x[0], x[1]+1)
	}
	return nil
}

// ErrOther is what a Refusal is.
var ErrOther = errors.New("the versions don't go together")

// Refusal is the error for one it doesn't work with.
func Refusal(other string) error {
	return fmt.Errorf("%w: the other side is SennitFS %q and this is %q, and only neighbours in the second number work together", ErrOther, other, Version)
}

const file = "version"

// Keep notes in a directory that this version uses it now. It refuses if a newer
// one did, as there is only a way up, one step at a time.
func Keep(dir string) error { return keep(dir, Version) }

func keep(dir, mine string) error {
	path := filepath.Join(dir, file)
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if was := strings.TrimSpace(string(b)); err == nil {
		if err := reads(mine, was); err != nil {
			return fmt.Errorf("%s: %w", dir, err)
		}
		if was == mine {
			return nil
		}
	}
	f, err := os.OpenFile(path+".new", os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(mine + "\n")
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Rename(path+".new", path)
}
