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
	Description: "Create one user for each person or program. A user can have access to buckets over S3, with S3 keys, to buckets through mounts and NFS servers, with a token, and to the web UI, with a password. USER is the name, or the access key if several users have the same name.",
	Commands: []*cli.Command{
		{
			Name: "list", Usage: "List users (secrets are not shown)",
			Run: ask(func(ctx context.Context, _ *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				l, err := c.Users(ctx)
				if err != nil {
					return err
				}
				fmt.Fprintln(w, "NAME\tACCESS KEY\tUID:GIDS\tWEB UI\tAPI\tTOKEN\tS3\tMOUNTS AND NFS")
				for _, u := range l {
					fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", u.Name, u.Key, ids(u), cmp.Or(u.UI, "-"), api(u), cmp.Or(u.Token, "-"), can(u, u.Grants), can(u, u.Mounts))
				}
				return nil
			}),
		},
		{
			Name: "create", Usage: "Create a user. The secret key is only shown once",
			Arguments: []cli.Argument{arg("name", "the new user")},
			Flags: append(access(), passwordFile(),
				&cli.StringFlag{Name: "key", Usage: "access key (default: generated)"},
				&cli.StringFlag{Name: "secret-file", Usage: "file with the secret key (default: generated)"}),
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
			Name: "access", Usage: "Change what a user has access to",
			Description: "Give everything the user should have access to. Any access you don't give is removed, except --uid and --gid, which only change if you give them.",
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
			Name: "password", Usage: "Change the web UI password of a user",
			Description: "The user is signed out everywhere.",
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
			Name: "secret", Usage: "Create a new S3 secret key for a user. It is only shown once",
			Description: "The old secret key stops working within 30 seconds. The access key stays the same.",
			Arguments:   []cli.Argument{arg("user", "the user")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				u, err := findUser(ctx, c, cmd)
				if err != nil {
					return err
				}
				if !u.UsesS3() {
					return fmt.Errorf("%s has no access over S3: see \"sennit user access --help\"", u.Name)
				}
				return putPassword(ctx, c, w, u, client.NewSecret(), "", false)
			}),
		},
		{
			Name: "token", Usage: "Create a token for a user, for mounts and NFS servers",
			Description: "Use the token file as key_file for \"sennit mount\" and NFS servers. It gives access to the buckets set with --mount, and always follows the current rights of the user. A user has one token: creating a new one revokes the old one.",
			Arguments:   []cli.Argument{arg("user", "the user")},
			Flags: []cli.Flag{
				&cli.StringFlag{Name: "out", Usage: "file to write, which must not exist yet. Use - to show the token instead", DefaultText: "ACCESSKEY.token"},
				&cli.BoolFlag{Name: "revoke", Usage: "revoke the token without creating a new one"}},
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
			Name: "api-token", Usage: "Create a token for the API. It is only shown once",
			Description: "A user with --api signs in to the API with it. A user has one API token: creating a new one replaces the old one.",
			Arguments:   []cli.Argument{arg("user", "the user")},
			Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, w *tabwriter.Writer) error {
				u, err := findUser(ctx, c, cmd)
				if err != nil {
					return err
				}
				if !u.API {
					return fmt.Errorf("%s can't use the API: see \"sennit user access --help\"", u.Name)
				}
				token, err := c.NewAPIToken(ctx, *u)
				if err == nil {
					fmt.Fprintf(w, "API token\t%s\nThis can't be shown again.\n", token)
				}
				return err
			}),
		},
		{
			Name: "delete", Usage: "Delete a user and their tokens",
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
		&cli.BoolFlag{Name: "admin", Usage: "access to all buckets over S3, mounts and NFS, and can create and delete buckets over S3"},
		&cli.StringSliceFlag{Name: "s3", Usage: "buckets the user can access over S3, separated by commas. NAME:ro is read only, \"*\" is all buckets"},
		&cli.StringSliceFlag{Name: "mount", Usage: "buckets the user can access through mounts and NFS servers, separated by commas. NAME:ro is read only, \"*\" is all buckets. Needs a token"},
		&cli.BoolFlag{Name: "control", Usage: "can manage the cluster with this command and their token, with the same rights as --ui write. This needs a new token, and removing it revokes the token"},
		&cli.StringFlag{Name: "ui", Usage: "web UI access: read (read only) or write (full access) (default: none)"},
		&cli.BoolFlag{Name: "api", Usage: "can use the API of the web UI servers, for what --ui allows. Needs an API token, which ends when you remove this"},
		&cli.StringFlag{Name: "uid", Usage: "user id for buckets with POSIX permissions. It sets which files the user can access over S3 and in the web UI, and owns the files they create. 0 for none"},
		&cli.StringFlag{Name: "gid", Usage: "group ids of the user, separated by commas, at most 16. New files get the first one (default: the same as --uid)"},
	}
}

// setIDs takes the uid and groups that were given.
func setIDs(cmd *cli.Command, u *meta.User) error {
	id := func(flag, v string) (uint32, error) {
		n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 32)
		if err != nil {
			return 0, fmt.Errorf("--%s %q: must be a number, 0 or higher", flag, v)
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

// api says whether a user may use the API, and has a token to do so.
func api(u *meta.User) string {
	switch {
	case !u.API:
		return "-"
	case len(u.APIToken) == 0:
		return "no token"
	}
	return "yes"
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
		return fmt.Errorf("--ui %q: must be read, write or none", u.UI)
	}
	if u.API = cmd.GetBool("api"); u.API && u.UI == "" {
		return errors.New("--api needs --ui read or --ui write, as it allows the same")
	}
	return setIDs(cmd, u)
}

func passwordFile() cli.Flag {
	return &cli.StringFlag{Name: "password-file", Usage: "file with the web UI password (default: generated)"}
}

func passwordFor(cmd *cli.Command, u *meta.User) (string, error) {
	p, err := secretIn(cmd, "password-file")
	if err == nil && p != "" && u.UI == "" {
		err = errors.New("--password-file is for the web UI, so it needs --ui")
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
		return "", fmt.Errorf("%s is empty", f)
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
			err = fmt.Errorf("several users are named %q: use the access key instead", who)
		case u.Name == who:
			found = u
		}
	}
	if err == nil && found == nil {
		err = fmt.Errorf("there is no user with the name or access key %q", who)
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
