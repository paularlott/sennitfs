package master

import (
	"time"

	"github.com/paularlott/sennitfs/internal/meta"
)

// trees removes what is in folders that were removed at once, bit by bit.
func (t *term) trees() {
	for sleep(t.ctx, time.Second) {
		for {
			left, fill := false, []uint64(nil)
			if t.view(func(v *meta.View) error { left, fill = v.TreesLeft(); return nil }) != nil || !left {
				break
			}
			var err error
			if len(fill) > 0 {
				err = t.m.own(t.ctx, "fill", &meta.Fill{Inos: fill}, nil)
			}
			if err == nil {
				err = t.asClient("trees-drop", &meta.DropTrees{}, nil)
			}
			if err != nil {
				if t.ctx.Err() == nil {
					t.log.Warn("removing what was in removed folders", "error", err)
				}
				break
			}
			if !sleep(t.ctx, 10*time.Millisecond) {
				return
			}
		}
	}
}
