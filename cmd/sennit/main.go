// Command sennit is clustered storage reached over S3 and NFS. One binary has
// every part and the command line.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/paularlott/sennit/internal/app"
	"github.com/paularlott/sennit/internal/wire"
)

const usage = `sennit: clustered storage over S3 and NFS

  sennit dev                          start a whole cluster on this machine to try
  sennit run -config FILE             run the roles in FILE
  sennit key                          make a new cluster key
  sennit mount -config FILE [-path BUCKET/FOLDER] FOLDER
                                      mount the storage here (Linux, as root), until stopped

These ask a running cluster. They need -config FILE or SENNIT_CONFIG, with any
configuration of the cluster (its masters and cluster key are used):

  sennit status                       masters, chunk servers and chunks
  sennit bucket list
  sennit bucket create NAME [-copies 2] [-uid 0] [-gid 0] [-file-mode 0644] [-dir-mode 0755]
  sennit bucket copies NAME N         change how many machines each chunk is on
  sennit bucket delete NAME           an empty one
  sennit user list
  sennit user create NAME [-admin] [-read a,b] [-write c,d] [-uid 0] [-gid 0]
  sennit user access KEY [-admin] [-read a,b] [-write c,d]
  sennit user delete KEY
  sennit server list
  sennit server drain NAME            move everything off a chunk server
  sennit server undrain NAME
  sennit server forget NAME           remove one that is gone for good

Flags come before or after the names. "*" stands for all buckets.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	args := os.Args[2:]
	var err error
	switch os.Args[1] {
	case "run":
		err = run(ctx, args)
	case "dev":
		err = dev(ctx, args)
	case "mount":
		err = mount(ctx, args)
	case "key":
		fmt.Println(wire.NewClusterKey())
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		err = ask(ctx, os.Args[1], args)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "sennit:", err)
		os.Exit(1)
	}
}

func logger(w io.Writer, level string) *slog.Logger {
	var l slog.Level
	if level != "" {
		if err := l.UnmarshalText([]byte(level)); err != nil {
			fmt.Fprintln(os.Stderr, "sennit: log_level:", err)
		}
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: l}))
}

func run(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	path := fs.String("config", os.Getenv("SENNIT_CONFIG"), "configuration `file`")
	var f app.Flags
	fs.BoolVar(&f.RecoverMaster, "recover-master", false, "this master's data was restored from a copy: catch up before taking part")
	fs.BoolVar(&f.TrustData, "trust-master-data", false, "take part with this master's data although it is known to be old. Acknowledged writes may be LOST")
	fs.BoolVar(&f.NewDisks, "accept-new-disks", false, "a chunk server's disk was replaced by an empty one")
	fs.Parse(args)
	c, err := app.Load(*path)
	if err != nil {
		return err
	}
	return app.Run(ctx, c, f, logger(os.Stderr, c.LogLevel))
}
