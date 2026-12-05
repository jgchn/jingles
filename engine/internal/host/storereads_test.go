package host

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

// Store reads are refused without a Store, bounded, and cut to what a summary
// shows.
func TestStoreReads(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	st.Schemas = testSchemas
	defer st.Close()
	t0 := time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)
	key := core.SubjectKey{Origin: "github", Kind: core.KindPR, ID: "o/r#7"}
	run := &core.Run{Agent: "bot", Subject: key, Status: core.RunSucceeded, TokenHash: "hash", AgentsConfigMap: "cm",
		Version: "v1", CreatedAt: t0}
	if err := st.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	if err := st.AppendAudit(ctx, &core.AuditEntry{RunID: run.ID, At: t0, Agent: "bot", Subject: key, Action: "pr.review",
		Method: "POST", Path: "/x", Body: "body", Marker: "marker", Summary: "reviewed", Outcome: core.AuditOK}); err != nil {
		t.Fatal(err)
	}
	since, until := t0.Add(-time.Hour), t0.Add(time.Hour)

	if _, err := (StoreReads{}).RunsQueued(ctx, since, until, "", 0, 10); !errors.Is(err, errNoReads) {
		t.Errorf("no store: %v", err)
	}
	r := StoreReads{Store: st}
	runs, err := r.RunsQueued(ctx, since, until, "", 0, 10)
	if err != nil || len(runs) != 1 || runs[0].Agent != "bot" || runs[0].TokenHash+runs[0].AgentsConfigMap+runs[0].Version != "" {
		t.Errorf("runs %+v, %v", runs, err)
	}
	es, err := r.AuditBetween(ctx, since, until, "", 0, 0, 10)
	if err != nil || len(es) != 1 || es[0].Summary != "reviewed" || es[0].Body+es[0].Marker+es[0].Method+es[0].Path != "" {
		t.Errorf("audit %+v, %v", es, err)
	}
	for name, err := range map[string]error{
		"window": func() error {
			_, err := r.RunsQueued(ctx, since, since.Add(adapter.MaxReadWindow+time.Second), "", 0, 10)
			return err
		}(),
		"empty": func() error { _, err := r.AuditBetween(ctx, since, since, "", 0, 0, 10); return err }(),
		"limit": func() error { _, err := r.RunsQueued(ctx, since, until, "", 0, adapter.MaxReadRows+1); return err }(),
	} {
		if err == nil || !strings.Contains(err.Error(), "a store read's") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, _, err := r.SubjectLabel(ctx, key); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("missing subject: %v", err)
	}
}
