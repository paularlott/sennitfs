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

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/wire"
)

var userCommand = &cli.Command{
	Name:        "user",
	Usage:       "Manage users: their S3 keys, web UI access and tokens",
	Description: "One user is one person or program. It has the buckets it may use over S3, with the S3 keys, and those for mounts and NFS servers, with a token, and if wanted access to the web UI. USER is the name, or the access key if several have that name.",
	Commands: []*cli.Command{
		{
			Name: "list", Usage: "List users, without their secrets",
			Run: ask(func(ctx context.Context, _ *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				l, err := c.Users(ctx)
				if err != nil {
					return err
				}
				fmt.Fprintln(w, "NAME\tACCESS KEY\tUID:GIDS\tWEB UI\tTOKEN\tS3\tMOUNTS AND NFS")
				for _, u := range l {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", u.Name, u.Key, ids(u), cmp.Or(u.UI, "-"), cmp.Or(u.Token, "-"), can(u, u.Grants), can(u, u.Mounts))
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
				show := secret == "" && n.User.UsesS3()
				if show {
					fmt.Fprintf(w, "secret key\t%s\n", n.Secret)
				}
				if password == "" && n.Password != "" {
					fmt.Fprintf(w, "web UI password\t%s\n", n.Password)
				}
				if show || password == "" && n.Password != "" {
					fmt.Fprintln(w, "This can't be shown again.")
				}
				return nil
			}),
		},
		{
			Name: "access", Usage: "Change what a user may do",
			Description: "The flags say all that the user may do from now on, over S3, with mounts and NFS and in the web UI. What isn't given is taken away, but for --uid and --gid, which stay unless given.",
			Arguments:   []cli.Argument{arg("user", "the user")},
			Flags:       append(access(), passwordFile()),
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				u, err := findUser(ctx, c, cmd)
				if err != nil {
					return err
				}
				fresh, hadS3, secret := u.UI == "", u.UsesS3(), ""
				if err := setAccess(cmd, u); err != nil {
					return err
				}
				password, err := passwordFor(cmd, u)
				if err != nil {
					return err
				}
				if !hadS3 && u.UsesS3() {
					secret = client.NewSecret() // nobody was shown the one there is
				}
				return putPassword(ctx, c, w, u, secret, password, fresh)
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
				return putPassword(ctx, c, w, u, "", password, true)
			}),
		},
		{
			Name: "secret", Usage: "Make a user a new S3 secret key and show it, once",
			Description: "The one before stops working within 30 seconds. The access key stays the same.",
			Arguments:   []cli.Argument{arg("user", "the user")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				u, err := findUser(ctx, c, cmd)
				if err != nil {
					return err
				}
				if !u.UsesS3() {
					return fmt.Errorf("%s has no bucket over S3: see \"sennit user access --help\"", u.Name)
				}
				return putPassword(ctx, c, w, u, client.NewSecret(), "", false)
			}),
		},
		{
			Name: "token", Usage: "Make a user's token, to mount their buckets with",
			Description: "The file is a key_file for \"sennit mount\" and for NFS servers. It gives access to the buckets of --mount, for reading only where that says so, and follows every change of them. A user has one token: a new one ends the one before.",
			Arguments:   []cli.Argument{arg("user", "the user")},
			Flags: []cli.Flag{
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
					p, err := wire.NewToken(ctx, u.Key, c.Do)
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
		&cli.BoolFlag{Name: "admin", Usage: "may use all buckets, over S3 and with mounts and NFS, and make and delete them over S3"},
		&cli.StringSliceFlag{Name: "s3", Usage: "buckets to use over S3, by comma; NAME:ro for reading only, \"*\" for all"},
		&cli.StringSliceFlag{Name: "mount", Usage: "buckets to use with mounts and NFS servers, by comma; NAME:ro for reading only, \"*\" for all. That needs a token"},
		&cli.BoolFlag{Name: "control", Usage: "manage the cluster with this command: their token then does for all of it, as much as --ui write. It counts from the next token on, and taking it away ends the token"},
		&cli.StringFlag{Name: "ui", Usage: "web UI: read for looking only, write for everything there; none unless given"},
		&cli.StringFlag{Name: "uid", Usage: "uid in buckets with POSIX permissions: S3 and the web UI go by it there, and it owns what they make; 0 for none"},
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
	var err error
	if u.Grants, err = grantsIn(cmd, "s3"); err != nil {
		return err
	}
	if u.Mounts, err = grantsIn(cmd, "mount"); err != nil {
		return err
	}
	u.Admin, u.UI, u.Control = cmd.GetBool("admin"), cmd.GetString("ui"), cmd.GetBool("control")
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

func putPassword(ctx context.Context, c *client.Client, w *tabwriter.Writer, u *meta.User, secret, password string, fresh bool) error {
	n, err := c.PutAccount(ctx, *u, secret, password, fresh)
	if err == nil && secret != "" {
		fmt.Fprintf(w, "access key\t%s\nsecret key\t%s\nThis can't be shown again.\n", u.Key, secret)
	}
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

// can says which buckets a user has in one way.
func can(u *meta.User, l []meta.Grant) string {
	if u.Admin {
		return "all"
	}
	return cmp.Or(grantText(l), "-")
}
