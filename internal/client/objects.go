package client

import (
	"context"

	"github.com/paularlott/sennitfs/internal/meta"
)

// RemoveVersion is RemoveObject for one version, or with none named for a bucket
// that may keep them. It says what became of it: nothing in a bucket that doesn't.
func (c *Client) RemoveVersion(ctx context.Context, r *meta.RemoveObject) (*meta.Gone, error) {
	var g *meta.Gone
	err := c.Do(ctx, "remove-object", r, &g)
	if g == nil {
		g = &meta.Gone{}
	}
	return g, err
}

// Version finds one version of an object, or the newest.
func (c *Client) Version(ctx context.Context, q *meta.QVersion) (*meta.FoundVersion, error) {
	return ask[meta.FoundVersion](c, ctx, "version", q)
}

func (c *Client) Versions(ctx context.Context, q *meta.QVersions) (*meta.VersionList, error) {
	return ask[meta.VersionList](c, ctx, "versions", q)
}

// MarkObject changes tags and locks of a version, and returns its id.
func (c *Client) MarkObject(ctx context.Context, r *meta.MarkObject) (*meta.Gone, error) {
	return do[meta.Gone](c, ctx, "mark-object", r)
}

// SetObjects changes what a bucket does with objects over S3.
func (c *Client) SetObjects(ctx context.Context, r *meta.SetObjects) (*meta.Bucket, error) {
	return do[meta.Bucket](c, ctx, "bucket-objects", r)
}

// DropVersions deletes all older versions and delete markers of objects whose path
// begins with a prefix. It says how many, and how many are locked and stay.
func (c *Client) DropVersions(ctx context.Context, bucket, prefix string) (deleted, locked int, err error) {
	r := &meta.DropVersions{Bucket: bucket, Prefix: prefix}
	for {
		d, err := do[meta.VersionsDropped](c, ctx, "versions-drop", r)
		if err != nil {
			return deleted, locked, err
		}
		deleted, locked, r.After = deleted+d.Deleted, locked+d.Locked, d.After
		if !d.More {
			return deleted, locked, nil
		}
	}
}

// Lifecycle returns the rules by which objects of a bucket are deleted in time.
func (c *Client) Lifecycle(ctx context.Context, bucket string) (*meta.Lifecycle, error) {
	return ask[meta.Lifecycle](c, ctx, "lifecycle", &meta.QLifecycle{Bucket: bucket})
}

// SetLifecycle replaces them all.
func (c *Client) SetLifecycle(ctx context.Context, bucket string, rules []meta.LifeRule) (*meta.Bucket, error) {
	return do[meta.Bucket](c, ctx, "bucket-lifecycle", &meta.SetLifecycle{Bucket: bucket, Rules: rules})
}
