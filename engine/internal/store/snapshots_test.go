package store

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

func init() {
	// The full fake's kind has every schema type.
	adapter.Register(adaptertest.FullInfo(nil))
}

// asLocal is a stored snapshot as its adapter reads its wire form.
func asLocal(t *testing.T, snap core.Snapshot) core.Snapshot {
	t.Helper()
	w, ok := snap.(*rpc.Snapshot)
	if !ok {
		t.Fatalf("stored snapshot %T is not in the wire form", snap)
	}
	l, err := rpc.Local(w.Wire())
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// migrateLegacy migrates origin's old snapshots as the engine does for an
// adapter in its process, and returns how many there were.
func migrateLegacy(t *testing.T, s *Store, origin string) int {
	t.Helper()
	old, err := s.LegacySnapshots(ctx, origin)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range old {
		snap, err := core.DecodeSnapshot(l.Stored)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.RewriteSnapshot(ctx, l, snap); err != nil {
			t.Fatal(err)
		}
	}
	if again, err := s.LegacySnapshots(ctx, origin); err != nil || len(again) != 0 {
		t.Fatalf("after migrating: %v, %v", again, err)
	}
	return len(old)
}

// A snapshot stored in the old form reads as ErrLegacySnapshot until it is
// migrated, and CEL then sees the Go types the adapter's own snapshot gives.
func TestLegacySnapshotMigration(t *testing.T) {
	s, _ := open(t)
	at := time.Date(2026, 5, 1, 12, 30, 0, 123456789, time.UTC)
	th := &adaptertest.Thing{
		Origin: adaptertest.FullName, ID: "a", Rev: 3, At: at, TTL: 90 * time.Minute, Tags: []string{"x", "y"},
		Counts: map[string]int{"up": 2}, Owner: "jo", Steps: []adaptertest.Step{{Name: "build", Took: time.Second}},
		Extra: map[string]any{"n": int64(7), "list": []any{"a", true}},
	}
	other := &adaptertest.Subject{Kind: adaptertest.KindItem, ID: "o/r#1", Ver: "abc"}
	stored, err := core.EncodeSnapshot(th)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO subjects (subject, origin, kind, snapshot, open, updated_at)
		VALUES (?, ?, ?, ?, 1, 1)`, th.Key(), th.Key().Origin, string(th.Key().Kind), stored); err != nil {
		t.Fatal(err)
	}
	if err := s.PutSubject(ctx, other, t0); err != nil {
		t.Fatal(err)
	}
	for _, agent := range []string{"bot", "fresh"} {
		if err := s.PutAgentSubject(ctx, &AgentSubject{Agent: agent, Subject: th.Key(), FirstSeen: t0, UpdatedAt: t0}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE agent_subjects SET snapshot = ? WHERE agent = 'bot'", stored); err != nil {
		t.Fatal(err)
	}

	if _, err := s.GetSubject(ctx, th.Key()); !errors.Is(err, ErrLegacySnapshot) {
		t.Errorf("an old snapshot reads as %v", err)
	}
	old, err := s.LegacySnapshots(ctx, adaptertest.FullName)
	if err != nil {
		t.Fatal(err)
	}
	want := []LegacySnapshot{{Subject: th.Key(), Stored: stored}, {Agent: "bot", Subject: th.Key(), Stored: stored}}
	if !reflect.DeepEqual(old, want) {
		t.Errorf("LegacySnapshots = %+v, want %+v", old, want)
	}
	// Another origin's snapshot, already in the wire form, is not listed.
	if l, err := s.LegacySnapshots(ctx, adaptertest.Name); err != nil || len(l) != 0 {
		t.Errorf("fake's old snapshots: %v, %v", l, err)
	}
	// A row that changed since it was listed is left as it is.
	if err := s.PutSubject(ctx, th, t0); err != nil {
		t.Fatal(err)
	}
	if err := s.RewriteSnapshot(ctx, old[0], other); err == nil {
		t.Error("rewrote a snapshot as another subject's")
	}
	if err := s.RewriteSnapshot(ctx, old[0], &adaptertest.Thing{Origin: adaptertest.FullName, ID: "a", Rev: 99}); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetSubject(ctx, th.Key()); err != nil || got.Version() != "3" {
		t.Errorf("a newer row was overwritten: %v, %v", got, err)
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE subjects SET snapshot = ? WHERE subject = ?", stored, th.Key()); err != nil {
		t.Fatal(err)
	}
	if n := migrateLegacy(t, s, adaptertest.FullName); n != 2 {
		t.Errorf("%d old snapshots, want 2", n)
	}

	wantCEL := th.CEL()
	got, err := s.GetSubject(ctx, th.Key())
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.CEL(), wantCEL) {
		t.Errorf("CEL after the migration is\n%#v\nwant\n%#v", got.CEL(), wantCEL)
	}
	if l, ok := asLocal(t, got).(*adaptertest.Thing); !ok || l.TTL != th.TTL || !l.At.Equal(at) {
		t.Errorf("the adapter reads %#v", asLocal(t, got))
	}
	a, err := s.GetAgentSubject(ctx, "bot", th.Key())
	if err != nil || !reflect.DeepEqual(a.Snapshot.CEL(), wantCEL) {
		t.Errorf("agent's snapshot after the migration: %+v, %v", a, err)
	}
	// And a snapshot stored new reads the same.
	if err := s.PutSubject(ctx, th, t0); err != nil {
		t.Fatal(err)
	}
	if got, err := s.GetSubject(ctx, th.Key()); err != nil || !reflect.DeepEqual(got.CEL(), wantCEL) {
		t.Errorf("CEL of a new snapshot: %v, %v", got, err)
	}
	cel := got.CEL()
	if _, ok := cel["at"].(time.Time); !ok {
		t.Errorf("at is %T", cel["at"])
	}
	if _, ok := cel["rev"].(int64); !ok {
		t.Errorf("rev is %T", cel["rev"])
	}
	if _, ok := cel["tags"].([]any); !ok {
		t.Errorf("tags is %T", cel["tags"])
	}
	if _, ok := cel["counts"].(map[string]any)["up"].(int64); !ok {
		t.Errorf("counts is %#v", cel["counts"])
	}
}
