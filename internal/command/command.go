// Package command has what the programs' command lines share.
package command

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime/debug"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/version"
)

// Exit ends the program with a code, without a word: all was said.
type Exit int

func (e Exit) Error() string { return fmt.Sprintf("exit code %d", int(e)) }

// Main runs the command that the arguments name, and ends the program if that
// fails.
func Main(ctx context.Context, root *cli.Command) {
	root.Version = Number()
	root.Suggestions = true
	if err := root.Execute(ctx); err != nil {
		if e, ok := errors.AsType[Exit](err); ok {
			os.Exit(int(e))
		}
		fmt.Fprintf(os.Stderr, "%s: %v\n", root.Name, err)
		if old := oneDash(os.Args[1:]); old != "" {
			fmt.Fprintf(os.Stderr, "Long flags take two dashes: -%s\n", old)
		}
		os.Exit(1)
	}
}

var longFlag = regexp.MustCompile(`^-[a-z][a-z0-9-]+(=|$)`)

// oneDash finds a long flag given with one dash, as they were at first.
func oneDash(args []string) string {
	for _, a := range args {
		if a == "--" {
			break
		}
		if longFlag.MatchString(a) {
			return a
		}
	}
	return ""
}

// Number is the version, with the commit this was built from if that is known.
func Number() string {
	b, ok := debug.ReadBuildInfo()
	if !ok {
		return version.Version
	}
	return number(b.Settings)
}

func number(settings []debug.BuildSetting) string {
	commit, changed := "", ""
	for _, s := range settings {
		switch {
		case s.Key == "vcs.revision":
			commit = s.Value[:min(7, len(s.Value))]
		case s.Key == "vcs.modified" && s.Value == "true":
			changed = ", with changes"
		}
	}
	if commit == "" {
		return version.Version
	}
	return version.Version + " (" + commit + changed + ")"
}
