// Package command has what the programs' command lines share.
package command

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"runtime/debug"

	"github.com/paularlott/cli"
)

// Main runs the command that the arguments name, and ends the program if that
// fails.
func Main(ctx context.Context, root *cli.Command) {
	root.Version = version()
	root.Suggestions = true
	if err := root.Execute(ctx); err != nil {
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

// version is made of the commit this was built from.
func version() string {
	if b, ok := debug.ReadBuildInfo(); ok && b.Main.Version != "" {
		return b.Main.Version
	}
	return "unknown"
}
