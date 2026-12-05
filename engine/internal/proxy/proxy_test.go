package proxy

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

// A call's Ledger settles an earlier entry of its own connection, and another
// connection's entry is not found and stays as it was.
func TestSettleOnlyTheCallsConnection(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	run := &core.Run{Agent: "bot", Subject: core.SubjectKey{Origin: "github", Kind: core.KindPR, ID: "o/r#1"}, Status: core.RunRunning, TokenHash: "hash"}
	if err := st.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	gh := &core.AuditEntry{RunID: run.ID, Agent: run.Agent, Subject: run.Subject, Method: "POST", Path: "/github/repos/o/r/issues/1/comments", Outcome: core.AuditOK}
	sl := &core.AuditEntry{RunID: run.ID, Agent: run.Agent, Subject: run.Subject, Method: "POST", Path: "/slack/chat.postMessage", Outcome: core.AuditUnknown}
	for _, e := range []*core.AuditEntry{gh, sl} {
		if err := st.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	c := &call{p: New(Deps{Store: st}), run: run, conn: "slack"}

	if err := c.Settle(ctx, &core.AuditEntry{RunID: run.ID, Seq: gh.Seq, Outcome: core.AuditRefused}); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("settling another connection's entry: %v", err)
	}
	if err := c.Settle(ctx, &core.AuditEntry{RunID: run.ID, Seq: sl.Seq, Outcome: core.AuditOK}); err != nil {
		t.Errorf("settling its own entry: %v", err)
	}
	es, err := st.RunAudit(ctx, run.ID)
	if err != nil || len(es) != 2 || es[0].Outcome != core.AuditOK || es[1].Outcome != core.AuditOK {
		t.Errorf("audit %+v, %v", es, err)
	}
}
