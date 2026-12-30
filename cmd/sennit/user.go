package main

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

var userCommand = &cli.Command{
	Name:  "user",
	Usage: "Manage S3 users",
	Commands: []*cli.Command{
		{
			Name: "list", Usage: "List users, without their secrets",
			Run: ask(func(ctx context.Context, _ *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				l, err := c.Users(ctx)
				if err != nil {
					return err
				}
				fmt.Fprintln(w, "NAME\tACCESS KEY\tUID:GID\tACCESS")
				for _, u := range l {
					fmt.Fprintf(w, "%s\t%s\t%d:%d\t%s\n", u.Name, u.Key, u.UID, u.GID, can(u))
				}
				return nil
			}),
		},
		{
			Name: "create", Usage: "Make a user and show the secret, once",
			Arguments: []cli.Argument{arg("name", "the new user")},
			Flags: append(append(access(), owner()...),
				&cli.StringFlag{Name: "key", Usage: "access key; made up unless given"},
				&cli.StringFlag{Name: "secret-file", Usage: "file with the secret; made up unless given"}),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				secret := ""
				if f := cmd.GetString("secret-file"); f != "" {
					b, err := os.ReadFile(f)
					if err != nil {
						return err
					}
					if secret = strings.TrimSpace(string(b)); secret == "" {
						return fmt.Errorf("%s has no secret in it", f)
					}
				}
				u, err := c.PutUser(ctx, meta.User{Name: cmd.GetStringArg("name"), Key: cmd.GetString("key"), Admin: cmd.GetBool("admin"),
					UID: cmd.GetUint32("uid"), GID: cmd.GetUint32("gid"), Grants: grants(cmd)}, secret)
				if err != nil {
					return err
				}
				fmt.Fprintf(w, "access key\t%s\n", u.User.Key)
				if secret == "" {
					fmt.Fprintf(w, "secret key\t%s\n", u.Secret)
					fmt.Fprintln(w, "The secret can't be shown again.")
				}
				return nil
			}),
		},
		{
			Name: "access", Usage: "Change what a user may do",
			Description: "The flags say all that the user may do from now on. What isn't given is taken away.",
			Arguments:   []cli.Argument{arg("key", "the user's access key")},
			Flags:       access(),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				l, err := c.Users(ctx)
				if err != nil {
					return err
				}
				key := cmd.GetStringArg("key")
				i := slices.IndexFunc(l, func(u *meta.User) bool { return u.Key == key })
				if i < 0 {
					return fmt.Errorf("no user has access key %q", key)
				}
				u := *l[i]
				u.Admin, u.Grants = cmd.GetBool("admin"), grants(cmd)
				_, err = c.PutUser(ctx, u, "")
				return err
			}),
		},
		{
			Name: "delete", Usage: "Delete a user",
			Arguments: []cli.Argument{arg("key", "the user's access key")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				return c.DeleteUser(ctx, cmd.GetStringArg("key"))
			}),
		},
	},
}

func access() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{Name: "admin", Usage: "may do anything"},
		&cli.StringFlag{Name: "read", Usage: "buckets to read, by comma; \"*\" for all"},
		&cli.StringFlag{Name: "write", Usage: "buckets to read and write, by comma; \"*\" for all"},
	}
}

func grants(cmd *cli.Command) (l []meta.Grant) {
	comma := func(r rune) bool { return r == ',' }
	for _, b := range strings.FieldsFunc(cmd.GetString("read"), comma) {
		l = append(l, meta.Grant{Bucket: b})
	}
	for _, b := range strings.FieldsFunc(cmd.GetString("write"), comma) {
		l = append(l, meta.Grant{Bucket: b, Write: true})
	}
	return l
}

// can says what a user may do.
func can(u *meta.User) string {
	if u.Admin {
		return "admin"
	}
	var l []string
	for _, g := range u.Grants {
		if g.Write {
			l = append(l, g.Bucket+" (write)")
		} else {
			l = append(l, g.Bucket+" (read)")
		}
	}
	return strings.Join(l, ", ")
}
