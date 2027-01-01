package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

var lifecycleCommand = &cli.Command{
	Name: "lifecycle", Usage: "Show or change the rules that automatically delete old files and old versions in a bucket",
	Arguments: []cli.Argument{arg("name", "the bucket")},
	Flags: []cli.Flag{
		&cli.StringFlag{Name: "rule", Usage: "name of the rule to add or replace (default: its prefix, or \"all\")"},
		&cli.StringFlag{Name: "prefix", Usage: "only files whose path starts with this, like logs/"},
		&cli.StringSliceFlag{Name: "tag", Usage: "only objects with this S3 tag, like keep=no. Can be given several times"},
		&cli.StringFlag{Name: "min-size", Usage: "only files of at least this size, like 1MB"},
		&cli.StringFlag{Name: "max-size", Usage: "only files smaller than this"},
		&cli.StringFlag{Name: "expire", Usage: "delete files after this long, like 30d. With versioning on, they are kept as old versions"},
		&cli.StringFlag{Name: "expire-from", Usage: "delete files from this day on, like 2027-12-31, instead of --expire"},
		&cli.StringFlag{Name: "old-versions", Usage: "permanently delete old versions after this long"},
		&cli.IntFlag{Name: "keep", Usage: "with --old-versions: always keep this many of the newest old versions of each file"},
		&cli.BoolFlag{Name: "markers", Usage: "remove delete markers that have no versions left"},
		&cli.StringFlag{Name: "uploads", Usage: "delete unfinished multipart uploads after this long"},
		&cli.StringFlag{Name: "remove", Usage: "remove the rule with this name"},
		&cli.BoolFlag{Name: "clear", Usage: "remove all rules"},
	},
	Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
		name := cmd.GetStringArg("name")
		r, err := givenRule(cmd)
		if err != nil {
			return err
		}
		was, err := c.Lifecycle(ctx, name)
		if err != nil {
			return err
		}
		remove, all := cmd.GetString("remove"), cmd.GetBool("clear")
		if (r != nil) && (remove != "" || all) || remove != "" && all {
			return errors.New("give a new rule, --remove or --clear, but only one of them")
		}
		rules := was.Rules
		at := func(id string) int { return slices.IndexFunc(rules, func(x meta.LifeRule) bool { return x.ID == id }) }
		switch {
		case all:
			rules = nil
		case remove != "":
			n := at(remove)
			if n < 0 {
				return fmt.Errorf("there is no rule %q", remove)
			}
			rules = slices.Delete(rules, n, n+1)
		case r != nil:
			if n := at(r.ID); n >= 0 {
				rules[n] = *r
			} else {
				rules = append(rules, *r)
			}
		}
		if all || remove != "" || r != nil {
			if _, err := c.SetLifecycle(ctx, name, rules); err != nil {
				return err
			}
		}
		if len(rules) == 0 {
			fmt.Fprintln(os.Stdout, "no rules: nothing is deleted automatically")
			return nil
		}
		fmt.Fprintln(w, "RULE\tWHICH\tWHAT")
		for _, x := range rules {
			what, which := x.Show()
			if x.Off {
				what = "off: " + what
			}
			fmt.Fprintf(w, "%s\t%s\t%s\n", x.ID, which, what)
		}
		return nil
	}),
}

// givenRule is the rule that the flags say, nil for none.
func givenRule(cmd *cli.Command) (*meta.LifeRule, error) {
	r := &meta.LifeRule{Prefix: cmd.GetString("prefix"), Markers: cmd.GetBool("markers")}
	r.ID = cmp.Or(cmd.GetString("rule"), r.Prefix, "all")
	var errs []error
	days := func(flag string) uint32 {
		s := cmd.GetString(flag)
		if s == "" {
			return 0
		}
		d, err := meta.ParseSpan(s)
		if day := 24 * time.Hour; err != nil || d%day != 0 {
			errs = append(errs, fmt.Errorf("--%s %q: must be a number of whole days, like 30d or 4w", flag, s))
			return 0
		}
		return uint32(d / (24 * time.Hour))
	}
	size := func(flag string) uint64 {
		s := cmd.GetString(flag)
		if s == "" {
			return 0
		}
		n, err := humanize.ParseBytes(s)
		if err != nil || n == 0 {
			errs = append(errs, fmt.Errorf("--%s %q: must be a size like 1MB", flag, s))
		}
		return n
	}
	r.Days, r.OldDays, r.Uploads = days("expire"), days("old-versions"), days("uploads")
	r.Min, r.Max = size("min-size"), size("max-size")
	if s := cmd.GetString("expire-from"); s != "" {
		t, err := time.Parse(time.DateOnly, s)
		if err != nil {
			errs = append(errs, fmt.Errorf("--expire-from %q: must be a day like 2027-12-31", s))
		}
		r.Date = t.UnixNano()
	}
	if n := cmd.GetInt("keep"); n < 0 || n > meta.MaxLifeKeep {
		errs = append(errs, fmt.Errorf("--keep must be from 1 to %d", meta.MaxLifeKeep))
	} else {
		r.OldKeep = uint32(n)
	}
	for _, s := range cmd.GetStringSlice("tag") {
		k, v, ok := strings.Cut(s, "=")
		if !ok || k == "" {
			errs = append(errs, fmt.Errorf("--tag %q: must be a name and a value, like keep=no", s))
			continue
		}
		if r.Tags == nil {
			r.Tags = map[string]string{}
		}
		r.Tags[k] = v
	}
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if r.ID == "all" && r.Prefix == "" && r.Tags == nil && r.Days+r.OldDays+r.Uploads+r.OldKeep == 0 && r.Date == 0 && !r.Markers && r.Min+r.Max == 0 {
		return nil, nil
	}
	if err := r.Valid(); err != nil {
		return nil, errors.New(err.Text)
	}
	return r, nil
}
