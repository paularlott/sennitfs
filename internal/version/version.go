// Package version says which version of SennitFS this is, and which others it
// works with: those with the same first two numbers.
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
const Version = "0.4.0"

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

// Works says whether this version works with another.
func Works(other string) bool { return works(Version, other) }

func works(a, b string) bool {
	x, ok := parse(a)
	y, ok2 := parse(b)
	return ok && ok2 && x[0] == y[0] && x[1] == y[1]
}

// Newer says whether another version's data can't be read by this one.
func Newer(other string) bool {
	x, ok := parse(other)
	y, _ := parse(Version)
	return !ok || x[0] > y[0] || x[0] == y[0] && x[1] > y[1]
}

// ErrOther is what a Refusal is.
var ErrOther = errors.New("the versions don't go together")

// Refusal is the error for one it doesn't work with.
func Refusal(other string) error {
	return fmt.Errorf("%w: the other side is SennitFS %q and this is %q, and the first two numbers have to be the same", ErrOther, other, Version)
}

const file = "version"

// Keep notes in a directory that this version uses it now. It refuses if a newer
// one did, as there is only a way up.
func Keep(dir string) error { return keep(dir, Version) }

func keep(dir, mine string) error {
	path := filepath.Join(dir, file)
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if was := strings.TrimSpace(string(b)); err == nil {
		x, ok := parse(was)
		if !ok {
			return fmt.Errorf("%s is damaged", path)
		}
		y, _ := parse(mine)
		if x[0] > y[0] || x[0] == y[0] && x[1] > y[1] {
			return fmt.Errorf("%s was used by SennitFS %s, and this is %s: going back isn't possible", dir, was, mine)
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
