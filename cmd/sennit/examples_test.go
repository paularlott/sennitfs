package main

import (
	"strings"
	"testing"

	"github.com/paularlott/cli"
)

// What the help shows has to be a command that there is, with its flags.
func TestExamples(t *testing.T) {
	root := newRoot()
	for p, l := range examples {
		c := root
		for name := range strings.FieldsSeq(p) {
			var next *cli.Command
			for _, sub := range c.Commands {
				if sub.Name == name {
					next = sub
				}
			}
			if next == nil {
				t.Fatalf("there is no command %q", p)
			}
			c = next
		}
		flags := map[string]bool{"config": true} // and whether it takes a value
		for _, f := range c.Flags {
			switch f := f.(type) {
			case *cli.BoolFlag:
				flags[f.Name] = false
			case *cli.StringFlag:
				flags[f.Name] = true
			case *cli.StringSliceFlag:
				flags[f.Name] = true
			case *cli.IntFlag:
				flags[f.Name] = true
			}
		}
		for _, e := range l {
			rest, ok := strings.CutPrefix(e, "sennit "+p)
			if !ok || len(e) > 77 {
				t.Errorf("%q isn't for %q or is too long", e, p)
			}
			args, value, quoted := 0, false, false
			for w := range strings.FieldsSeq(rest) {
				if name, ok := strings.CutPrefix(w, "--"); ok {
					if value, ok = flags[name]; !ok {
						t.Errorf("%q: no flag --%s", e, name)
					}
					continue
				}
				if value || quoted {
					value, quoted = false, strings.Count(w, `"`) == 1 != quoted
					continue
				}
				args++
			}
			least, most := 0, len(c.Arguments)
			for _, a := range c.Arguments {
				if a, ok := a.(*cli.StringArg); ok && a.Required {
					least++
				}
			}
			if args < least || args > most && c.MaxArgs == 0 {
				t.Errorf("%q has %d arguments, not %d to %d", e, args, least, most)
			}
		}
	}
}
