package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/paularlott/cli"

	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
	"github.com/paularlott/sennit/internal/wire"
)

var userCommand = &cli.Command{
	Name:        "user",
	Usage:       "Manage users: their S3 keys, web UI access and tokens",
	Description: "One user is one person or program. It has S3 keys, the buckets it may use, and if wanted access to the web UI and a token to mount its buckets with. USER is the name, or the access key if several have that name.",
	Commands: []*cli.Command{
		{
			Name: "list", Usage: "List users, without their secrets",
			Run: ask(func(ctx context.Context, _ *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				l, err := c.Users(ctx)
				if err != nil {
					return err
				}
				fmt.Fprintln(w, "NAME\tACCESS KEY\tUID:GIDS\tWEB UI\tTOKEN\tACCESS")
				for _, u := range l {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n", u.Name, u.Key, ids(u), cmp.Or(u.UI, "-"), cmp.Or(u.Token, "-"), can(u))
				}
				return nil
			}),
		},
		{
			Name: "create", Usage: "Make a user and show the secret, once",
			Arguments: []cli.Argument{arg("name", "the new user")},
			Flags: append(access(), passwordFile(),
				&cli.StringFlag{Name: "key", Usage: "access key; made up unless given"},
				&cli.StringFlag{Name: "secret-file", Usage: "file with the secret; made up unless given"}),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				secret, err := secretIn(cmd, "secret-file")
				if err != nil {
					return err
				}
				u := meta.User{Name: cmd.GetStringArg("name"), Key: cmd.GetString("key")}
				if err := setAccess(cmd, &u); err != nil {
					return err
				}
				password, err := passwordFor(cmd, &u)
				if err != nil {
					return err
				}
				n, err := c.PutAccount(ctx, u, secret, password, true)
				if err != nil {
					return err
				}
				fmt.Fprintf(w, "access key\t%s\n", n.User.Key)
				if secret == "" {
					fmt.Fprintf(w, "secret key\t%s\n", n.Secret)
				}
				if password == "" && n.Password != "" {
					fmt.Fprintf(w, "web UI password\t%s\n", n.Password)
				}
				if secret == "" || password == "" && n.Password != "" {
					fmt.Fprintln(w, "This can't be shown again.")
				}
				return nil
			}),
		},
		{
			Name: "access", Usage: "Change what a user may do",
			Description: "The flags say all that the user may do from now on, in S3, with the token and in the web UI. What isn't given is taken away, but for --uid and --gid, which stay unless given.",
			Arguments:   []cli.Argument{arg("user", "the user")},
			Flags:       append(access(), passwordFile()),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				u, err := findUser(ctx, c, cmd)
				if err != nil {
					return err
				}
				fresh := u.UI == ""
				if err := setAccess(cmd, u); err != nil {
					return err
				}
				password, err := passwordFor(cmd, u)
				if err != nil {
					return err
				}
				return putPassword(ctx, c, w, u, password, fresh)
			}),
		},
		{
			Name: "password", Usage: "Give a user of the web UI a new password",
			Description: "Whoever is signed in with the old one is signed out.",
			Arguments:   []cli.Argument{arg("user", "the user")},
			Flags:       []cli.Flag{passwordFile()},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				u, err := findUser(ctx, c, cmd)
				if err != nil {
					return err
				}
				if u.UI == "" {
					return fmt.Errorf("%s has no access to the web UI: see \"sennit user access --help\"", u.Name)
				}
				password, err := passwordFor(cmd, u)
				if err != nil {
					return err
				}
				return putPassword(ctx, c, w, u, password, true)
			}),
		},
		{
			Name: "token", Usage: "Make a user's token, to mount their buckets with",
			Description: "The file is a key_file for \"sennit mount\" and for NFS servers. It gives access to the user's buckets, for reading only where the user may only read, and follows every change of that. A user has one token: a new one ends the one before.",
			Arguments:   []cli.Argument{arg("user", "the user")},
			Flags: []cli.Flag{
				&cli.BoolFlag{Name: "control", Usage: "the token may also look after the cluster on the command line. That includes making users and keys, so give it only to who may do everything"},
				&cli.StringFlag{Name: "out", Usage: "file to write, which can't be there yet; - shows the token instead", DefaultText: "ACCESSKEY.token"},
				&cli.BoolFlag{Name: "revoke", Usage: "end the token, and make no new one"}},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				u, err := findUser(ctx, c, cmd)
				if err != nil {
					return err
				}
				if cmd.GetBool("revoke") {
					return c.RevokeToken(ctx, u.Key)
				}
				make := func() ([]byte, error) {
					p, err := wire.NewToken(ctx, u.Key, cmd.GetBool("control"), c.Do)
					if err != nil {
						return nil, err
					}
					return []byte(p.Token() + "\n"), nil
				}
				out := cmp.Or(cmd.GetString("out"), u.Key+".token")
				if out == "-" {
					b, err := make()
					if err == nil {
						_, err = os.Stdout.Write(b)
					}
					return err
				}
				if err := writeNew(out, "sennit user token "+u.Key+" --revoke", make); err != nil {
					return err
				}
				fmt.Fprintf(os.Stderr, "The token of %s is in %s. Whoever has the file can do what the token may.\n", u.Name, out)
				return nil
			}),
		},
		{
			Name: "delete", Usage: "Delete a user, with the token",
			Arguments: []cli.Argument{arg("user", "the user")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
				u, err := findUser(ctx, c, cmd)
				if err != nil {
					return err
				}
				return c.DeleteUser(ctx, u.Key)
			}),
		},
	},
}

func access() []cli.Flag {
	return []cli.Flag{
		&cli.BoolFlag{Name: "admin", Usage: "may use all buckets, and make and delete them over S3"},
		&cli.StringFlag{Name: "read", Usage: "buckets to read, by comma; \"*\" for all"},
		&cli.StringFlag{Name: "write", Usage: "buckets to read and write, by comma; \"*\" for all"},
		&cli.StringFlag{Name: "ui", Usage: "web UI: read for looking only, write for everything there; none unless given"},
		&cli.StringFlag{Name: "uid", Usage: "uid that S3 and the web UI hold them to, by owner and mode of files and folders, and that owns what they make there; 0 for none, when only the bucket counts"},
		&cli.StringFlag{Name: "gid", Usage: "their groups, by comma, at most 16; the first is that of new files. The same as --uid unless given with it"},
	}
}

// setIDs takes the uid and groups that were given.
func setIDs(cmd *cli.Command, u *meta.User) error {
	id := func(flag, v string) (uint32, error) {
		n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 32)
		if err != nil {
			return 0, fmt.Errorf("--%s %q: it is a number from 0 on", flag, v)
		}
		return uint32(n), nil
	}
	if v := cmd.GetString("uid"); v != "" {
		n, err := id("uid", v)
		if err != nil {
			return err
		}
		if u.UID, u.GIDs = n, []uint32{n}; n == 0 {
			u.GIDs = nil
		}
	}
	if v := cmd.GetString("gid"); v != "" {
		u.GIDs = nil
		for _, g := range strings.Split(v, ",") {
			n, err := id("gid", g)
			if err != nil {
				return err
			}
			u.GIDs = append(u.GIDs, n)
		}
	}
	return nil
}

func ids(u *meta.User) string {
	if u.UID == 0 {
		return "-"
	}
	var l []string
	for _, g := range u.GIDs {
		l = append(l, strconv.FormatUint(uint64(g), 10))
	}
	return fmt.Sprintf("%d:%s", u.UID, strings.Join(l, ","))
}

func setAccess(cmd *cli.Command, u *meta.User) error {
	u.Admin, u.Grants, u.UI = cmd.GetBool("admin"), grants(cmd), cmd.GetString("ui")
	switch u.UI {
	case "none":
		u.UI = ""
	case "", meta.UIRead, meta.UIWrite:
	default:
		return fmt.Errorf("--ui %q: it is read, write or none", u.UI)
	}
	return setIDs(cmd, u)
}

func passwordFile() cli.Flag {
	return &cli.StringFlag{Name: "password-file", Usage: "file with the password for the web UI; made up unless given"}
}

func passwordFor(cmd *cli.Command, u *meta.User) (string, error) {
	p, err := secretIn(cmd, "password-file")
	if err == nil && p != "" && u.UI == "" {
		err = errors.New("--password-file is for the web UI, so --ui is needed with it")
	}
	return p, err
}

// secretIn reads the file that a flag names.
func secretIn(cmd *cli.Command, flag string) (string, error) {
	f := cmd.GetString(flag)
	if f == "" {
		return "", nil
	}
	b, err := os.ReadFile(f)
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("%s has nothing in it", f)
	}
	return s, nil
}

func putPassword(ctx context.Context, c *client.Client, w *tabwriter.Writer, u *meta.User, password string, fresh bool) error {
	n, err := c.PutAccount(ctx, *u, "", password, fresh)
	if err == nil && password == "" && n.Password != "" {
		fmt.Fprintf(w, "web UI password\t%s\nThis can't be shown again.\n", n.Password)
	}
	return err
}

// findUser finds a user by access key, or by a name that only one has.
func findUser(ctx context.Context, c *client.Client, cmd *cli.Command) (*meta.User, error) {
	l, err := c.Users(ctx)
	if err != nil {
		return nil, err
	}
	who := cmd.GetStringArg("user")
	var found *meta.User
	for _, u := range l {
		switch {
		case u.Key == who:
			return u, nil
		case u.Name == who && found != nil:
			err = fmt.Errorf("several users are named %q: give the access key", who)
		case u.Name == who:
			found = u
		}
	}
	if err == nil && found == nil {
		err = fmt.Errorf("no user has the name or access key %q", who)
	}
	return found, err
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
