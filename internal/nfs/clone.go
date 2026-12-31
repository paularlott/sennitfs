package nfs

import (
	"strconv"
	"strings"

	"github.com/paularlott/sennitfs/internal/tree"
)

// CloneOptions are what a user can ask of Clone.
type CloneOptions struct {
	Exclude  []string // as for tree.Filter
	UID, GID *uint32
	Delete   bool
	All      bool
	DryRun   bool
	Say      func(what, path string) `json:"-"`
	Failed   func(path, why string)  `json:"-"`
}

// cloneRequest starts it.
type cloneRequest struct {
	CloneOptions
	Target string   // had from the folder copied to
	Names  []string // that would be made in that, for a dry run
	Tell   bool     // each file
}

// cloneLine is one of the answer. The last has Result.
type cloneLine struct {
	What   string       `json:",omitempty"`
	Path   string       `json:",omitempty"`
	Why    string       `json:",omitempty"` // it failed
	Result *tree.Result `json:",omitempty"`
	Error  string       `json:",omitempty"`
	Missed int          `json:",omitempty"` // lines that weren't read in time
	End    bool         `json:",omitempty"`
}

func (l *cloneLine) last() bool { return l.End }

// Unescape undoes how the kernel writes spaces and such in lists of mounts, as
// \040.
func Unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
