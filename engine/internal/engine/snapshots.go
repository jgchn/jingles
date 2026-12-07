package engine

import (
	"context"
	"fmt"

	"github.com/jgchn/jingles/adapterkit/adapter"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
)

// migrateSnapshots rewrites conn's snapshots stored before the wire form in it,
// read by its adapter's code (engadapter.LegacyDecoder), once per connection
// and before its first Poll. It reports whether they all are: until then the
// connection's watches wait, since its stored snapshots do not read.
func (e *Engine) migrateSnapshots(ctx context.Context, conn string) bool {
	if e.migrated[conn] {
		return true
	}
	if err := e.migrateConn(ctx, conn); err != nil {
		e.alert(ctx, "adapter", fmt.Sprintf("Connection %s waits until its stored snapshots are migrated: %v", conn, err), nil)
		return false
	}
	e.migrated[conn] = true
	return true
}

func (e *Engine) migrateConn(ctx context.Context, conn string) error {
	old, err := e.d.Store.LegacySnapshots(ctx, conn)
	if err != nil || len(old) == 0 {
		return err
	}
	h, err := e.d.Sources.Handle(ctx, conn)
	if err != nil {
		return err
	}
	dec, ok := adapter.As[engadapter.LegacyDecoder](h)
	if !ok {
		return fmt.Errorf("its adapter cannot read them")
	}
	for _, l := range old {
		snap, err := dec.DecodeLegacy(ctx, l.Stored)
		if err != nil {
			return fmt.Errorf("subject %s: %w", l.Subject, err)
		}
		if err := e.d.Store.RewriteSnapshot(ctx, l, snap); err != nil {
			return fmt.Errorf("subject %s: %w", l.Subject, err)
		}
	}
	e.d.Log.Info("migrated stored snapshots", "connection", conn, "count", len(old))
	return nil
}
