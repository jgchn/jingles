package engine

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// Snapshots stored before the wire form are migrated through the adapter
// before the connection's first Poll, which waits until they are: while the
// adapter is down, nothing polls.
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
	src := h.src
	src.polls = 0
	h.ads.SetDown(fake, true)
	h.e = New(h.deps)
	if err := h.e.Start(h.ctx); err != nil {
		t.Fatal(err)
	}
	h.step()
	if src.polls != 0 || len(h.alerts.sent) == 0 {
		t.Errorf("polled %d times before the snapshots were migrated, alerts %v", src.polls, h.alerts.sent)
	}

	h.ads.SetDown(fake, false)
	h.step()
	if src.polls != 1 {
		t.Errorf("polls %d", src.polls)
	}
	if left, err := h.st.LegacySnapshots(h.ctx, fake); err != nil || len(left) != 0 {
		t.Errorf("snapshots left in the old form: %v, %v", left, err)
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
}
