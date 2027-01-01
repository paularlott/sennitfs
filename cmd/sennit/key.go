package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

var keyCommand = &cli.Command{
	Name:        "key",
	Usage:       "Make keys for the parts of a cluster, and take them away",
	Description: "The cluster key is for the masters: they sign the keys of all others with it. Any other part has a key of its own, which key_file in its configuration names. People and programs that use buckets don't need one: they are users, see \"sennit user\".",
	Commands: []*cli.Command{
		{
			Name: "cluster", Usage: "Make and show a new cluster key, for a new cluster",
			Run: func(context.Context, *cli.Command) error {
				fmt.Println(wire.NewClusterKey())
				return nil
			},
		},
		connecting(&cli.Command{
			Name: "create", Usage: "Make a key for a part and write it to a file",
			Description: "The private key is made here and is nowhere but in the file: the masters keep only what the key may do. The key of a chunk server has to have the chunk server's name.",
			Arguments:   []cli.Argument{arg("name", "the new key's name")},
			Flags: append(buckets(),
				&cli.StringSliceFlag{Name: "role", Usage: "what it is for: " + wire.JoinRoles(wire.Roles) + ". Can be given several times, for a process with several parts", Required: true},
				&cli.StringFlag{Name: "out", Usage: "file to write, which can't be there yet; - shows the key instead", DefaultText: "NAME.key"}),
			Run: ask(createKey),
		}),
		connecting(&cli.Command{
			Name: "list", Usage: "List the keys and what they may do",
			Run: ask(func(ctx context.Context, _ *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				var l []*meta.Key
				if err := c.Query(ctx, "keys", &meta.QKeys{}, &l); err != nil {
					return err
				}
				fmt.Fprintln(w, "NAME\tROLES\tBUCKETS\tMADE\tID")
				for _, k := range l {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", k.Name, strings.Join(k.Roles, ","), within(k), time.Unix(0, k.Created).Format(time.DateTime), meta.ShortID(k.ID))
				}
				return nil
			}),
		}),
		connecting(&cli.Command{
			Name: "allow", Usage: "Change which buckets a key is for",
			Description: "The flags say all that the key is for from now on. What isn't given is taken away. Its file stays as it is.",
			Arguments:   []cli.Argument{arg("name", "the key")},
			Flags:       append(buckets(), &cli.BoolFlag{Name: "all-buckets", Usage: "all there are and will be"}),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				l, err := bucketGrants(cmd)
				if err != nil {
					return err
				}
				if cmd.GetBool("all-buckets") == (len(l) > 0) {
					return errors.New("give --bucket or --all-buckets")
				}
				warnMissing(ctx, c, l)
				return c.Do(ctx, "key-allow", &meta.AllowKey{Name: cmd.GetStringArg("name"), Limited: len(l) > 0, Grants: l}, nil)
			}),
		}),
		connecting(&cli.Command{
			Name: "revoke", Usage: "Make a key useless, for ever",
			Description: "The masters refuse it at once, and chunk servers within seconds.",
			Arguments:   []cli.Argument{arg("name", "the key")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				return c.Do(ctx, "key-revoke", &meta.RevokeKey{Name: cmd.GetStringArg("name")}, nil)
			}),
		}),
		connecting(rotateCommand),
		connecting(renewCommand),
	},
}

func buckets() []cli.Flag {
	return []cli.Flag{&cli.StringSliceFlag{Name: "bucket", Usage: "only this bucket; NAME:ro for reading only. Can be given several times, for the roles s3, nfs and mount"}}
}

// bucketGrants reads --bucket.
func bucketGrants(cmd *cli.Command) ([]meta.Grant, error) { return grantsIn(cmd, "bucket") }

// grantsIn reads a flag with buckets: NAME, or NAME:ro for reading only.
func grantsIn(cmd *cli.Command, flag string) (l []meta.Grant, err error) {
	for _, v := range cmd.GetStringSlice(flag) {
		for _, b := range strings.Split(v, ",") {
			name, how, ok := strings.Cut(strings.TrimSpace(b), ":")
			if name == "" || ok && how != "ro" && how != "rw" {
				return nil, fmt.Errorf("--%s %q: it is NAME or NAME:ro", flag, b)
			}
			l = append(l, meta.Grant{Bucket: name, Write: how != "ro"})
		}
	}
	if cmd.HasFlag(flag) && len(l) == 0 {
		return nil, fmt.Errorf("--%s needs a name", flag)
	}
	return l, nil
}

// warnMissing says which of the buckets aren't there: a key can be made before
// its bucket, but the name may be mistyped.
func warnMissing(ctx context.Context, c *client.Client, l []meta.Grant) {
	for _, g := range l {
		if _, err := c.Bucket(ctx, g.Bucket); meta.CodeOf(err) == meta.NoBucket {
			fmt.Fprintf(os.Stderr, "sennit: warning: there is no bucket %s yet\n", g.Bucket)
		}
	}
}

func createKey(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) (err error) {
	grants, err := bucketGrants(cmd)
	if err != nil {
		return err
	}
	n := &meta.NewKey{Name: cmd.GetStringArg("name"), Limited: len(grants) > 0, Grants: grants}
	var roles []wire.Role
	for _, r := range cmd.GetStringSlice("role") {
		for r := range strings.SplitSeq(r, ",") {
			n.Roles, roles = append(n.Roles, r), append(roles, wire.Role(r))
		}
	}
	if err := wire.CheckKey(n.Name, roles); err != nil {
		return err
	}
	out := cmd.GetString("out")
	if out == "-" {
		p, err := wire.NewKey(ctx, n, c.Do)
		if err != nil {
			return err
		}
		warnMissing(ctx, c, grants)
		b, err := p.File()
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(b)
		return err
	}
	if out == "" {
		out = n.Name + ".key"
	}
	if err := writeKey(ctx, out, n, c); err != nil {
		return err
	}
	warnMissing(ctx, c, grants)
	fmt.Fprintf(os.Stderr, "The key %s is in %s. Whoever has the file can do what the key may.\n", n.Name, out)
	return nil
}

// writeKey makes a key in a new file.
func writeKey(ctx context.Context, out string, n *meta.NewKey, c *client.Client) error {
	return writeNew(out, "sennit key revoke "+n.Name, func() ([]byte, error) {
		p, err := wire.NewKey(ctx, n, c.Do)
		if err != nil {
			return nil, err
		}
		return p.File()
	})
}

// writeNew writes what fn makes to a new file. That is there first, so that no key
// is made which can't be written. undo is the command that takes the key back.
func writeNew(out, undo string, fn func() ([]byte, error)) (err error) {
	f, err := os.OpenFile(out, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	made := false
	defer func() {
		f.Close()
		if err != nil {
			os.Remove(out)
			if made {
				err = fmt.Errorf("%w. It was made all the same: \"%s\" takes it back", err, undo)
			}
		}
	}()
	b, err := fn()
	if err != nil {
		return err
	}
	made = true
	if _, err := f.Write(b); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return meta.SyncDir(filepath.Dir(out))
}

// within says which buckets a key is for.
func within(k *meta.Key) string {
	if !k.Limited {
		return "all"
	}
	return grantText(k.Grants)
}

func grantText(grants []meta.Grant) string {
	var l []string
	for _, g := range grants {
		if g.Write {
			l = append(l, g.Bucket)
		} else {
			l = append(l, g.Bucket+":ro")
		}
	}
	return strings.Join(l, ", ")
}
