package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dustin/go-humanize"

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/client"
	"github.com/paularlott/sennit/internal/meta"
)

// parse takes flags from before, between and after the other arguments.
func parse(fs *flag.FlagSet, args []string) (rest []string) {
	for {
		fs.Parse(args)
		if args = fs.Args(); len(args) == 0 {
			return rest
		}
		rest, args = append(rest, args[0]), args[1:]
	}
}

type mode uint32

func (m *mode) String() string { return fmt.Sprintf("%04o", uint32(*m)) }
func (m *mode) Set(s string) error {
	v, err := strconv.ParseUint(s, 8, 12)
	*m = mode(v)
	return err
}

func ask(ctx context.Context, what string, args []string) error {
	fs := flag.NewFlagSet(what, flag.ExitOnError)
	path := fs.String("config", os.Getenv("SENNIT_CONFIG"), "configuration `file`")
	copies := fs.Int("copies", 2, "machines each chunk is on")
	uid, gid := fs.Uint("uid", 0, "owner"), fs.Uint("gid", 0, "group")
	fileMode, dirMode := mode(0644), mode(0755)
	fs.Var(&fileMode, "file-mode", "of files made over S3")
	fs.Var(&dirMode, "dir-mode", "of folders made over S3")
	admin := fs.Bool("admin", false, "may do anything")
	read, write := fs.String("read", "", "buckets, by comma"), fs.String("write", "", "buckets to read and write, by comma")
	key, secret := fs.String("key", "", "access key (made up)"), fs.String("secret-file", "", "file with the secret (made up)")
	args = parse(fs, args)
	for len(args) < 2 {
		args = append(args, "")
	}
	verb, name := args[0], args[1]

	if !slices.Contains([]string{"status", "bucket", "user", "server"}, what) {
		return fmt.Errorf("unknown command %q; try \"sennit help\"", what)
	}
	if *path == "" {
		return errors.New("give -config FILE or set SENNIT_CONFIG")
	}
	conf, err := app.Load(*path)
	if err != nil {
		return err
	}
	remote, err := conf.Remote()
	if err != nil {
		return err
	}
	c := client.New(client.Config{Cluster: remote, Gateway: fmt.Sprintf("cli-%d-%d", os.Getpid(), time.Now().UnixNano()), Kind: "cli", Patience: 15 * time.Second})
	defer c.Close()
	w := tabwriter.NewWriter(os.Stdout, 0, 8, 2, ' ', 0)
	defer w.Flush()

	grants := func() (l []meta.Grant) {
		for _, b := range strings.FieldsFunc(*read, comma) {
			l = append(l, meta.Grant{Bucket: b})
		}
		for _, b := range strings.FieldsFunc(*write, comma) {
			l = append(l, meta.Grant{Bucket: b, Write: true})
		}
		return l
	}
	switch what + " " + verb {
	case "status ":
		return status(ctx, c, w)
	case "bucket list":
		l, err := c.Buckets(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintln(w, "BUCKET\tCOPIES\tITEMS\tSIZE\tCREATED")
		for _, b := range l {
			fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%s\n", b.Name, b.Copies, b.Files, humanize.IBytes(uint64(b.Bytes)), time.Unix(0, b.Created).Format(time.DateTime))
		}
		return nil
	case "bucket create":
		_, err := c.CreateBucket(ctx, &meta.CreateBucket{Name: name, Copies: *copies, FileMode: uint32(fileMode), DirMode: uint32(dirMode), UID: uint32(*uid), GID: uint32(*gid)})
		return err
	case "bucket copies":
		if len(args) < 3 {
			return errors.New("how many copies?")
		}
		n, err := strconv.Atoi(args[2])
		if err != nil {
			return err
		}
		_, err = c.UpdateBucket(ctx, &meta.UpdateBucket{Name: name, Copies: n})
		return err
	case "bucket delete":
		return c.DeleteBucket(ctx, name)
	case "user list":
		l, err := c.Users(ctx)
		if err != nil {
			return err
		}
		fmt.Fprintln(w, "NAME\tACCESS KEY\tUID:GID\tACCESS")
		for _, u := range l {
			fmt.Fprintf(w, "%s\t%s\t%d:%d\t%s\n", u.Name, u.Key, u.UID, u.GID, access(u))
		}
		return nil
	case "user create":
		sec := ""
		if *secret != "" {
			b, err := os.ReadFile(*secret)
			if err != nil {
				return err
			}
			sec = strings.TrimSpace(string(b))
		}
		u, err := c.PutUser(ctx, meta.User{Name: name, Key: *key, Admin: *admin, UID: uint32(*uid), GID: uint32(*gid), Grants: grants()}, sec)
		if err != nil {
			return err
		}
		fmt.Fprintf(w, "access key\t%s\n", u.User.Key)
		if sec == "" {
			fmt.Fprintf(w, "secret key\t%s\n", u.Secret)
			fmt.Fprintln(w, "The secret can't be shown again.")
		}
		return nil
	case "user access":
		l, err := c.Users(ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(l, func(u *meta.User) bool { return u.Key == name })
		if i < 0 {
			return fmt.Errorf("no user has access key %q", name)
		}
		u := *l[i]
		u.Admin, u.Grants = *admin, grants()
		_, err = c.PutUser(ctx, u, "")
		return err
	case "user delete":
		return c.DeleteUser(ctx, name)
	case "server list":
		s, err := c.Status(ctx)
		if err != nil {
			return err
		}
		servers(w, s)
		return nil
	case "server drain", "server undrain":
		return c.DrainServer(ctx, name, verb == "drain")
	case "server forget":
		return c.Do(ctx, "server-forget", &meta.ForgetServer{ID: name}, nil)
	}
	return fmt.Errorf("unknown command \"%s %s\"; try \"sennit help\"", what, verb)
}

func comma(r rune) bool { return r == ',' }

func access(u *meta.User) string {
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

func status(ctx context.Context, c *client.Client, w *tabwriter.Writer) error {
	s, err := c.Status(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "MASTER\tADDRESS\tSTATE\tEPOCH\tLAST ENTRY\tAPPLIED")
	for _, m := range s.Masters {
		mode := m.Mode
		if !m.Reachable {
			mode = fmt.Sprintf("NOT ANSWERING for %.0fs", m.SecondsSinceSeen)
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%d\t%d\t%d\n", m.ID, m.Addr, mode, m.Epoch, m.LastIndex, m.Applied)
	}
	fmt.Fprintln(w)
	servers(w, s)
	fmt.Fprintln(w)
	r := s.Repair
	if r.LastRound == 0 {
		fmt.Fprintln(w, "chunks\tnot looked through yet by this master")
	} else {
		fmt.Fprintf(w, "chunks\t%d, looked through %s\n", r.Scanned, humanize.Time(time.Unix(0, r.LastRound)))
		fmt.Fprintf(w, "too few copies\t%d\n", r.Under)
		fmt.Fprintf(w, "too many copies\t%d\n", r.Over)
		fmt.Fprintf(w, "no copy left\t%d\n", r.Lost)
		fmt.Fprintf(w, "unused\t%d\n", r.Unused)
	}
	fmt.Fprintf(w, "being repaired\t%d (%d copies made, %d removed since this master became active)\n", r.Repairing, r.CopiesMade, r.CopiesCut)
	return nil
}

func servers(w *tabwriter.Writer, s *meta.Status) {
	fmt.Fprintln(w, "CHUNK SERVER\tMACHINE\tSTATE\tDISK\tUSED\tFREE\tCHUNKS")
	for _, x := range s.Servers {
		state := "up"
		if !x.Up {
			state = fmt.Sprintf("DOWN for %s", time.Duration(x.DownFor*1e9).Round(time.Second))
		}
		if x.Draining {
			state += ", draining"
		}
		if len(x.DiskStats) == 0 {
			fmt.Fprintf(w, "%s\t%s\t%s\t\t\t\t\n", x.ID, x.Machine, state)
		}
		for _, d := range x.DiskStats {
			if d.Error != "" {
				fmt.Fprintf(w, "%s\t%s\t%s\t%s\tFAILED: %s\t\t\n", x.ID, x.Machine, state, d.Path, d.Error)
				continue
			}
			fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%d\n", x.ID, x.Machine, state, d.Path, humanize.IBytes(d.Used), humanize.IBytes(d.Free), d.Chunks)
		}
	}
}
