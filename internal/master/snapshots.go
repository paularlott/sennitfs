package master

import (
	"context"
	"errors"
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
	"github.com/paularlott/sennitfs/internal/watch"
)

// SnapshotName is what one made at a time is called.
func SnapshotName(at time.Time) string { return at.Format("2006-01-02_1504") }

// snapshots makes those that are due by the clock of this machine, deletes those
// whose time is over, and drops what deleted ones had, bit by bit.
func (t *term) snapshots(fill *watch.Filler) {
	for sleep(t.ctx, 3*time.Second) {
		var due []string
		var over []meta.DeleteSnapshot
		var left bool
		now := time.Now()
		_, zone := now.Zone()
		t.view(func(v *meta.View) error {
			due, over = v.SnapshotsNow(logNow(v), zone)
			left = v.Dropping()
			return nil
		})
		for _, b := range due {
			s, err := t.snapshot(&meta.TakeSnapshot{Bucket: b, Name: SnapshotName(now), Due: true, Zone: zone})
			if err == nil || meta.CodeOf(err) != meta.Changed && t.ctx.Err() == nil {
				t.madeSnapshot(b, err)
			}
			if err != nil && meta.CodeOf(err) != meta.Changed && t.ctx.Err() == nil {
				t.log.Warn("making a snapshot", "bucket", b, "error", err)
			} else if err == nil {
				t.log.Info("made a snapshot", "bucket", b, "name", s.Name)
			}
		}
		for _, s := range over {
			if err := t.m.own(t.ctx, "snapshot-delete", &s, nil); err != nil {
				t.log.Warn("deleting an old snapshot", "bucket", s.Bucket, "name", s.Name, "error", err)
				break
			}
			t.log.Info("deleted an old snapshot", "bucket", s.Bucket, "name", s.Name)
			left = true
		}
		for left && sleep(t.ctx, 10*time.Millisecond) {
			err := t.m.own(t.ctx, "snapshots-drop", &meta.DropSnapshots{}, nil)
			var e *meta.Error
			if errors.As(err, &e) && e.Code == meta.Unfilled {
				err = fill.Fill(t.ctx, e.Ino)
			}
			if err != nil {
				if t.ctx.Err() == nil {
					t.log.Warn("dropping what deleted snapshots had", "error", err)
				}
				break
			}
			t.view(func(v *meta.View) error { left = v.Dropping(); return nil })
		}
	}
}

// snapshot makes one as if somebody had asked for it, so that what others hold or
// have in journals is in it.
func (t *term) snapshot(r *meta.TakeSnapshot) (*meta.Snapshot, error) {
	ctx, cancel := context.WithTimeout(t.ctx, time.Minute)
	defer cancel()
	c := meta.NewCommand("snapshot", r)
	x, err := t.hub.Command(ctx, 0, c, t.m.state, func() (*meta.Reply, error) { return t.m.do(ctx, c) })
	if err != nil {
		return nil, err
	}
	if x.Err != nil {
		return nil, x.Err
	}
	var s meta.Snapshot
	return &s, meta.Decode(x.Body, &s)
}
