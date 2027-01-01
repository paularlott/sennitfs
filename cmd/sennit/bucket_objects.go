package main

import (
	"context"
	"errors"
	"fmt"
	"text/tabwriter"

	"github.com/dustin/go-humanize"
	"github.com/paularlott/cli"

	"github.com/paularlott/sennitfs/internal/client"
	"github.com/paularlott/sennitfs/internal/meta"
)

// What a bucket does with objects over S3: versions and locks.

func objectFlags(otherwise string) []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "versioning", Usage: "\"on\" keeps the old version when a file is replaced or deleted over S3 or in the web UI. \"suspended\" keeps existing versions but adds no new ones. Changes made through mounts and NFS are not versioned (default: " + otherwise + ")"},
		&cli.StringFlag{Name: "object-lock", Usage: "\"on\" lets S3 clients lock files for a time. \"governance 30d\" locks all new uploads, and S3 admins can unlock them. \"compliance 7y\" locks all new uploads, and nobody can unlock them. This turns versioning on, and neither can be turned off again (default: " + otherwise + ")"},
	}
}

// givenObjects is what the flags of objectFlags say, nil for nothing.
func givenObjects(cmd *cli.Command) (*meta.SetObjects, error) {
	r := &meta.SetObjects{}
	if s := cmd.GetString("versioning"); s != "" {
		v, err := meta.ParseVersioning(s)
		if err != nil {
			return nil, err
		}
		r.Versioning = &v
	}
	if s := cmd.GetString("object-lock"); s != "" {
		l, err := meta.ParseLockRule(s)
		if err != nil {
			return nil, err
		}
		r.Lock = l
	}
	if r.Versioning == nil && r.Lock == nil {
		return nil, nil
	}
	return r, nil
}

// forNew puts what can be put into the making of a bucket there, and returns the
// rest, nil for none.
func forNew(r *meta.SetObjects, b *meta.CreateBucket) (*meta.SetObjects, error) {
	if r == nil {
		return nil, nil
	}
	if v := r.Versioning; v != nil && *v == meta.Suspended {
		return nil, errors.New("--versioning: a new bucket has no versions yet, so use on or off")
	}
	b.Lock = r.Lock != nil
	if b.Lock && r.Versioning != nil && *r.Versioning == meta.Unversioned {
		return nil, errors.New("--object-lock needs versioning, so --versioning can't be off")
	}
	b.Versioned = r.Versioning != nil && *r.Versioning == meta.Versioned
	if b.Lock && r.Lock.Mode != 0 {
		return &meta.SetObjects{Bucket: b.Name, Lock: r.Lock}, nil
	}
	return nil, nil
}

func versionsText(b *meta.Bucket) string {
	if b.Versioning == meta.Unversioned {
		return "-"
	}
	s := meta.ShowVersioning(b.Versioning)
	if b.Lock != nil {
		s += ", lock " + meta.ShowLockRule(b.Lock)
	}
	if b.OldVersions > 0 {
		s += fmt.Sprintf(", %d old (%s)", b.OldVersions, humanize.IBytes(uint64(b.OldBytes)))
	}
	return s
}

var deleteVersions = &cli.Command{
	Name: "delete-versions", Usage: "Delete all old versions and delete markers in a bucket. Current files and locked versions are kept",
	Arguments: []cli.Argument{arg("name", "the bucket")},
	Flags:     []cli.Flag{&cli.StringFlag{Name: "prefix", Usage: "only for files whose path starts with this (default: all)"}},
	Run: ask(func(ctx context.Context, cmd *cli.Command, c *client.Client, _ *tabwriter.Writer) error {
		deleted, locked, err := c.DropVersions(ctx, cmd.GetStringArg("name"), cmd.GetString("prefix"))
		fmt.Printf("%d deleted", deleted)
		if locked > 0 {
			fmt.Printf(", %d locked ones were kept", locked)
		}
		fmt.Println()
		return err
	}),
}
