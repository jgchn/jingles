package engine

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
)

// legacySource is the fake source with an adapter's own reading of old
// snapshots, which fails while broken is set.
type legacySource struct {
	*fakeSource
	broken bool
	polls  int
	read   []string
}

func (s *legacySource) Poll(ctx context.Context, w adapter.Watch) ([]adapter.Change, error) {
	s.polls++
	// The adapter gets its own type, as from its own pod.
	for k, snap := range w.Last {
		if _, ok := snap.(*item); !ok {
			return nil, errors.New("Last of " + k.String() + " is not the fake's own type")
		}
	}
	return s.fakeSource.Poll(ctx, w)
}

func (s *legacySource) DecodeLegacy(_ context.Context, stored string) (core.Snapshot, error) {
	if s.broken {
		return nil, errors.New("adapter down")
	}
	s.read = append(s.read, stored)
	return core.DecodeSnapshot(stored)
}

var _ engadapter.LegacyDecoder = (*legacySource)(nil)

// Snapshots stored before the wire form are migrated through the adapter
// before the connection's first Poll, which waits until they are.
func TestLegacySnapshotsMigrateBeforeTheFirstPoll(t *testing.T) {
	h := newHarness(t)
	h.src.set("a", "v1")
	h.step()
	h.finish("a", "DONE")
	if got := h.summary("a"); !slices.Equal(got, []string{"first_sight/succeeded/v1"}) {
		t.Fatalf("runs = %q", got)
	}

	// The controller restarts on a database whose snapshots are in the old form.
	old, err := core.EncodeSnapshot(&item{ID: "a", Ver: "v1"})
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(h.dataDir, "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"UPDATE subjects SET snapshot = ?", "UPDATE agent_subjects SET snapshot = ?"} {
		if _, err := db.Exec(q, old); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	src := &legacySource{fakeSource: h.src, broken: true}
	h.deps.Sources = &engadapter.Connections{
		Connection: h.deps.Sources.(*engadapter.Connections).Connection,
		Open:       func(context.Context, string, adapter.Connection) (any, error) { return src, nil },
	}
	h.e = New(h.deps)
	if err := h.e.Start(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.step()
	if src.polls != 0 || len(h.alerts.sent) == 0 {
		t.Errorf("polled %d times before the snapshots were migrated, alerts %v", src.polls, h.alerts.sent)
	}

	src.broken = false
	h.step()
	if src.polls != 1 || len(src.read) != 2 {
		t.Errorf("polls %d, old snapshots read %d", src.polls, len(src.read))
	}
	snap, err := h.st.GetSubject(h.ctx, itemKey("a"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := snap.(*rpc.Snapshot); !ok || snap.Version() != "v1" || snap.CEL()["state"] != "open" {
		t.Errorf("stored snapshot %#v", snap)
	}
	// The agent's state kept its baseline, so the same version runs nothing.
	if got := h.summary("a"); !slices.Equal(got, []string{"first_sight/succeeded/v1"}) {
		t.Errorf("runs after the migration = %q", got)
	}
	h.step()
	if len(src.read) != 2 {
		t.Errorf("migrated again: %d reads", len(src.read))
	}
}
