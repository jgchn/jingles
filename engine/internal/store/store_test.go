package store

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
)

var (
	ctx    = context.Background()
	t0     = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	prRepo = "inference-sim/inference-sim"
	pr     = adaptertest.Key(adaptertest.KindItem, prRepo+"#42")
)

func open(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "jingles.db")
	s, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	s.Schemas = testSchemas
	t.Cleanup(func() { s.Close() })
	return s, path
}

func TestMigrations(t *testing.T) {
	s, path := open(t)
	if v, err := s.Version(ctx); err != nil || v != len(migrations) {
		t.Fatalf("version = %d, %v", v, err)
	}
	var mode string
	if err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil || mode != "wal" {
		t.Errorf("journal_mode = %q, %v", mode, err)
	}
	if err := s.SetKV(ctx, "k", "v", t0); err != nil {
		t.Fatal(err)
	}
	// A database from before incremental auto_vacuum: the next open switches it,
	// which takes a VACUUM.
	if _, err := s.db.ExecContext(ctx, "PRAGMA auto_vacuum = NONE"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "VACUUM"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	// Reopening applies nothing new and keeps the data.
	s2, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	s2.Schemas = testSchemas
	if v, _ := s2.GetKV(ctx, "k"); v != "v" {
		t.Errorf("kv after reopen = %q", v)
	}
	var vacuum int
	if err := s2.db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&vacuum); err != nil || vacuum != 2 {
		t.Errorf("auto_vacuum = %d, %v; want 2 (incremental)", vacuum, err)
	}
	// A database from a newer binary is refused rather than misread.
	if _, err := s2.db.ExecContext(ctx, "PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	s2.Close()
	if _, err := Open(ctx, path); err == nil {
		t.Error("want an error for a newer database")
	}
}

func TestRuns(t *testing.T) {
	s, _ := open(t)
	r := &core.Run{Agent: "pr-reviewer", Subject: pr, Trigger: "new_code",
		Version: "abc", Status: core.RunQueued, AgentsConfigMap: "jingles-agents-5f7c", TokenHash: "h1", CreatedAt: t0}
	if err := s.CreateRun(ctx, r); err != nil || r.ID == 0 {
		t.Fatalf("CreateRun: %v, id %d", err, r.ID)
	}
	other := &core.Run{Agent: "pr-fixer", Subject: pr, Trigger: "next", Status: core.RunSucceeded, CreatedAt: t0}
	if err := s.CreateRun(ctx, other); err != nil {
		t.Fatal(err)
	}
	// Token hashes are unique, but runs without one may share "".
	if err := s.CreateRun(ctx, &core.Run{Agent: "x", Subject: pr, Status: core.RunQueued, TokenHash: "h1", CreatedAt: t0}); err == nil {
		t.Error("duplicate token hash accepted")
	}

	got, err := s.RunByTokenHash(ctx, "h1")
	if err != nil || got.ID != r.ID || got.CreatedAt != t0 || got.StartedAt != (time.Time{}) || got.Subject != pr {
		t.Fatalf("RunByTokenHash = %+v, %v", got, err)
	}
	if _, err := s.RunByTokenHash(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Errorf("empty hash: %v", err)
	}

	active, err := s.ActiveRuns(ctx)
	if err != nil || len(active) != 1 || active[0].ID != r.ID {
		t.Errorf("ActiveRuns = %v, %v", active, err)
	}

	r.Status, r.EndState, r.Detail, r.CostUSD = core.RunSucceeded, "CONTINUE", "2 findings", 1.25
	r.StartedAt, r.EndedAt = t0.Add(time.Minute), t0.Add(10*time.Minute)
	if err := s.UpdateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	got, _ = s.GetRun(ctx, r.ID)
	if got.EndState != "CONTINUE" || got.CostUSD != 1.25 || got.EndedAt != t0.Add(10*time.Minute) {
		t.Errorf("after update: %+v", got)
	}
	if active, _ := s.ActiveRuns(ctx); len(active) != 0 {
		t.Errorf("ActiveRuns after end = %v", active)
	}
	if err := s.UpdateRun(ctx, &core.Run{ID: 999}); !errors.Is(err, ErrNotFound) {
		t.Errorf("update of a missing run: %v", err)
	}
	if _, err := s.GetRun(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("get of a missing run: %v", err)
	}

	runs, err := s.SubjectRuns(ctx, pr, "pr-reviewer", 10)
	if err != nil || len(runs) != 1 || runs[0].ID != r.ID {
		t.Errorf("SubjectRuns(pr-reviewer) = %v, %v", runs, err)
	}
	if runs, _ := s.SubjectRuns(ctx, pr, "", 10); len(runs) != 2 || runs[0].ID != other.ID {
		t.Errorf("SubjectRuns(all) should be newest first: %v", runs)
	}
}

func TestSubjects(t *testing.T) {
	s, _ := open(t)
	if _, err := s.GetSubject(ctx, pr); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing subject: %v", err)
	}
	snap := &adaptertest.Subject{Kind: adaptertest.KindItem, ID: prRepo + "#42", Ver: "abc", Author: "jgchn", Labels: []string{"ready"}}
	if err := s.PutSubject(ctx, snap, t0); err != nil {
		t.Fatal(err)
	}
	snap.Ver = "def"
	if err := s.PutSubject(ctx, snap, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSubject(ctx, pr)
	if err != nil || got.Version() != "def" || got.CEL()["author"] != "jgchn" || local(t, got).Labels[0] != "ready" {
		t.Errorf("GetSubject = %+v, %v", got, err)
	}

	issue := adaptertest.Key(adaptertest.KindNote, prRepo+"#43")
	if err := s.PutSubject(ctx, &adaptertest.Subject{Kind: adaptertest.KindNote, ID: prRepo + "#43", Labels: []string{"bug"}}, t0); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetSubject(ctx, issue); got.Key().Kind != adaptertest.KindNote || local(t, got).Labels[0] != "bug" {
		t.Errorf("issue = %+v", got)
	}
}

// local is a stored snapshot as the fake adapter reads it.
func local(t *testing.T, snap core.Snapshot) *adaptertest.Subject {
	t.Helper()
	return asLocal(t, snap).(*adaptertest.Subject)
}

func TestAgentSubjects(t *testing.T) {
	s, _ := open(t)
	if _, err := s.GetAgentSubject(ctx, "pr-reviewer", pr); !errors.Is(err, ErrNotFound) {
		t.Errorf("first sight: %v", err)
	}
	a := &AgentSubject{Agent: "pr-reviewer", Subject: pr, Snapshot: &adaptertest.Subject{Kind: adaptertest.KindItem, ID: prRepo + "#42", Ver: "abc"},
		FirstSeen: t0, HoldSince: t0, HoldVersion: "abc", HoldTrigger: "new_code", UpdatedAt: t0}
	if err := s.PutAgentSubject(ctx, a); err != nil {
		t.Fatal(err)
	}
	if err := s.PutAgentSubject(ctx, &AgentSubject{Agent: "pr-fixer", Subject: pr, FirstSeen: t0, UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	held, err := s.HeldSubjects(ctx, "pr-reviewer")
	if err != nil || len(held) != 1 || held[0] != pr {
		t.Errorf("HeldSubjects = %v, %v", held, err)
	}

	a.Rounds, a.Dormant, a.HoldSince, a.HoldVersion, a.LastVersion = 2, true, time.Time{}, "", "abc"
	if err := s.PutAgentSubject(ctx, a); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetAgentSubject(ctx, "pr-reviewer", pr)
	if err != nil || got.Rounds != 2 || !got.Dormant || !got.HoldSince.IsZero() || got.LastVersion != "abc" || got.Snapshot.Version() != "abc" {
		t.Errorf("GetAgentSubject = %+v, %v", got, err)
	}
	if held, _ := s.HeldSubjects(ctx, "pr-reviewer"); len(held) != 0 {
		t.Errorf("released hold still listed: %v", held)
	}
	if got, _ := s.GetAgentSubject(ctx, "pr-fixer", pr); got.Snapshot != nil {
		t.Errorf("no snapshot should stay nil, got %+v", got.Snapshot)
	}
}

func TestAudit(t *testing.T) {
	s, _ := open(t)
	run := &core.Run{Agent: "issue-reviewer", Subject: pr, Status: core.RunRunning, CreatedAt: t0}
	if err := s.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	add := func(action string, outcome core.AuditOutcome, at time.Time) *core.AuditEntry {
		e := &core.AuditEntry{RunID: run.ID, At: at, Agent: run.Agent, Subject: pr, Action: action,
			Method: "POST", Path: "/repos/" + prRepo + "/issues/42/comments", Outcome: outcome}
		if err := s.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	first := add("issue.comment", core.AuditPending, t0)
	second := add("issue.assign", core.AuditRefused, t0.Add(time.Second))
	third := add("issue.comment", core.AuditPending, t0.Add(2*time.Second))
	if first.Seq != 1 || second.Seq != 2 || third.Seq != 3 {
		t.Errorf("seqs = %d %d %d", first.Seq, second.Seq, third.Seq)
	}

	first.Outcome, first.Status, first.ResponseID, first.Body = core.AuditOK, 201, "1001", "Can I assign you, @alice?"
	first.Marker = "<!-- issue-reviewer run=1 call=1 -->"
	if err := s.SettleAudit(ctx, first); err != nil {
		t.Fatal(err)
	}
	third.Outcome = core.AuditUnknown
	if err := s.SettleAudit(ctx, third); err != nil {
		t.Fatal(err)
	}

	all, err := s.RunAudit(ctx, run.ID)
	if err != nil || len(all) != 3 || all[0].ResponseID != "1001" || all[0].Body == "" || !all[1].At.Equal(t0.Add(time.Second)) {
		t.Errorf("RunAudit = %+v, %v", all, err)
	}
	comments, err := s.SubjectAudit(ctx, pr, "issue-reviewer", "issue.comment")
	if err != nil || len(comments) != 2 || comments[0].Seq != 3 {
		t.Errorf("SubjectAudit should be newest first: %+v, %v", comments, err)
	}
	unsettled, err := s.UnsettledAudit(ctx)
	if err != nil || len(unsettled) != 1 || unsettled[0].Seq != 3 {
		t.Errorf("UnsettledAudit = %+v, %v", unsettled, err)
	}
	if err := s.AppendAudit(ctx, &core.AuditEntry{RunID: 999, Agent: "x", Subject: pr, Outcome: core.AuditOK}); err == nil {
		t.Error("audit for a missing run accepted")
	}
	if err := s.SettleAudit(ctx, &core.AuditEntry{RunID: run.ID, Seq: 99}); !errors.Is(err, ErrNotFound) {
		t.Errorf("settle of a missing entry: %v", err)
	}
}

func TestPingsOncePerHead(t *testing.T) {
	s, _ := open(t)
	for _, c := range []struct {
		kind, head string
		want       bool
	}{
		{"ready", "abc", true},
		{"ready", "abc", false},
		{"blocked", "abc", true},
		{"ready", "def", true},
	} {
		got, err := s.RecordPing(ctx, c.kind, pr, c.head, t0)
		if err != nil || got != c.want {
			t.Errorf("RecordPing(%s, %s) = %v, %v; want %v", c.kind, c.head, got, err, c.want)
		}
	}
	if err := s.ForgetPing(ctx, "ready", pr, "abc"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.RecordPing(ctx, "ready", pr, "abc", t0); err != nil || !got {
		t.Errorf("RecordPing after ForgetPing = %v, %v; want true", got, err)
	}
}

func TestScriptStateAndKV(t *testing.T) {
	s, _ := open(t)
	if _, err := s.GetScriptState(ctx, "pr-assigner", pr, "abc"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing state: %v", err)
	}
	if err := s.PutScriptState(ctx, "pr-assigner", pr, "abc", json.RawMessage(`{"decision":"skip"}`), t0); err != nil {
		t.Fatal(err)
	}
	if err := s.PutScriptState(ctx, "pr-assigner", pr, "abc", json.RawMessage(`{"decision":"assign"}`), t0); err != nil {
		t.Fatal(err)
	}
	v, err := s.GetScriptState(ctx, "pr-assigner", pr, "abc")
	if err != nil || string(v) != `{"decision":"assign"}` {
		t.Errorf("GetScriptState = %s, %v", v, err)
	}
	if _, err := s.GetScriptState(ctx, "pr-ci-approver", pr, "abc"); !errors.Is(err, ErrNotFound) {
		t.Error("state is per agent")
	}
	if err := s.PutScriptState(ctx, "pr-assigner", pr, "abc", json.RawMessage(`not json`), t0); err == nil {
		t.Error("non-JSON state accepted")
	}

	if _, err := s.GetKV(ctx, "paused"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing kv: %v", err)
	}
	if err := s.SetKV(ctx, "paused", "true", t0); err != nil {
		t.Fatal(err)
	}
	if err := s.SetKV(ctx, "paused", "false", t0); err != nil {
		t.Fatal(err)
	}
	if v, _ := s.GetKV(ctx, "paused"); v != "false" {
		t.Errorf("kv = %q", v)
	}
}
