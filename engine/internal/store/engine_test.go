package store

import (
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
)

func TestMarks(t *testing.T) {
	s, _ := open(t)
	if m, err := s.GetMarks(ctx, "pr-reviewer", pr); err != nil || m != (Marks{}) {
		t.Fatalf("unset marks = %+v, %v", m, err)
	}
	want := Marks{ActiveAt: t0, AckedAt: t0.Add(time.Minute)}
	if err := s.PutMarks(ctx, "pr-reviewer", pr, want); err != nil {
		t.Fatal(err)
	}
	want.ActiveAt = t0.Add(time.Hour)
	if err := s.PutMarks(ctx, "pr-reviewer", pr, want); err != nil {
		t.Fatal(err)
	}
	if m, err := s.GetMarks(ctx, "pr-reviewer", pr); err != nil || m != want {
		t.Errorf("marks = %+v, %v", m, err)
	}
	if m, _ := s.GetMarks(ctx, "pr-fixer", pr); m != (Marks{}) {
		t.Errorf("another agent's marks = %+v", m)
	}
}

func TestPendingPings(t *testing.T) {
	s, _ := open(t)
	p := PendingPing{Agent: "pr-reviewer", Subject: pr, EndState: "READY", Kind: "ready", Version: "abc", CreatedAt: t0}
	if err := s.PutPendingPing(ctx, p); err != nil {
		t.Fatal(err)
	}
	// A newer end state replaces the agent's pending ping.
	p.Kind, p.Version, p.RunVersion, p.Detail, p.CreatedAt = "rejected", "def", "abc", "duplicate", t0.Add(time.Minute)
	if err := s.PutPendingPing(ctx, p); err != nil {
		t.Fatal(err)
	}
	other := PendingPing{Agent: "pr-fixer", Subject: pr, Kind: "blocked", Version: "abc", CreatedAt: t0}
	if err := s.PutPendingPing(ctx, other); err != nil {
		t.Fatal(err)
	}
	got, err := s.PendingPings(ctx)
	if err != nil || len(got) != 2 || got[0] != other || got[1] != p {
		t.Fatalf("pending = %+v, %v", got, err)
	}
	if err := s.DeletePendingPing(ctx, "pr-fixer", pr); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.PendingPings(ctx); len(got) != 1 || got[0] != p {
		t.Errorf("after delete = %+v", got)
	}
}

func TestOpenSnapshots(t *testing.T) {
	s, _ := open(t)
	for _, snap := range []core.Snapshot{
		&adaptertest.Subject{Kind: adaptertest.KindItem, ID: "2", Ver: "b"},
		&adaptertest.Subject{Kind: adaptertest.KindItem, ID: "1", Ver: "a"},
		&adaptertest.Subject{Kind: adaptertest.KindItem, ID: "5", Ver: "e", ClosedAt: t0},
		&adaptertest.Subject{Kind: adaptertest.KindNote, ID: "3"},
		&adaptertest.Subject{Kind: adaptertest.KindNote, ID: "6", ClosedAt: t0},
		&adaptertest.Subject{Kind: adaptertest.KindItem, ID: "4"},
	} {
		if err := s.PutSubject(ctx, snap, t0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.OpenSnapshots(ctx, adaptertest.Name, adaptertest.KindItem)
	if err != nil || len(got) != 3 || got[0].Version() != "a" || got[1].Version() != "b" {
		t.Errorf("OpenSnapshots = %v, %v", got, err)
	}
	if got, err := s.OpenSnapshots(ctx, adaptertest.Name, adaptertest.KindNote); err != nil || len(got) != 1 || got[0].Key().ID != "3" {
		t.Errorf("OpenSnapshots of issues = %v, %v", got, err)
	}
	if got, err := s.OpenSnapshots(ctx, "fake-other", adaptertest.KindItem); err != nil || len(got) != 0 {
		t.Errorf("another origin's = %v, %v", got, err)
	}
	if got, err := s.ClosedSnapshots(ctx, adaptertest.Name, adaptertest.KindItem, t0); err != nil || len(got) != 1 || got[0].Version() != "e" {
		t.Errorf("ClosedSnapshots = %v, %v", got, err)
	}
	if got, err := s.ClosedSnapshots(ctx, adaptertest.Name, adaptertest.KindItem, t0.Add(time.Second)); err != nil || len(got) != 0 {
		t.Errorf("ClosedSnapshots after they closed = %v, %v", got, err)
	}
}

func TestWatchedSince(t *testing.T) {
	s, _ := open(t)
	for i, want := range []time.Time{t0, t0} {
		if got, err := s.WatchedSince(ctx, "issue-reviewer", prRepo, t0.Add(time.Duration(i)*time.Hour)); err != nil || !got.Equal(want) {
			t.Errorf("WatchedSince #%d = %v, %v", i, got, err)
		}
	}
	if got, _ := s.WatchedSince(ctx, "issue-implementer", prRepo, t0.Add(time.Hour)); !got.Equal(t0.Add(time.Hour)) {
		t.Errorf("another agent's = %v", got)
	}
}

func TestFailedRunsSinceUsesAnIndex(t *testing.T) {
	s, _ := open(t)
	var plan string
	rows, err := s.db.QueryContext(ctx, "EXPLAIN QUERY PLAN SELECT "+runCols+
		" FROM runs WHERE status = ? AND ended_at >= ? ORDER BY id DESC", string(core.RunFailed), 0)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "; "
	}
	if !strings.Contains(plan, "runs_status_ended (status=? AND ended_at>?)") {
		t.Errorf("plan = %s", plan)
	}
}

func TestProduced(t *testing.T) {
	s, _ := open(t)
	run := &core.Run{Agent: "pr-fixer", Subject: pr, Status: core.RunRunning, CreatedAt: t0}
	if err := s.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	for _, e := range []*core.AuditEntry{
		{RunID: run.ID, At: t0, Agent: run.Agent, Subject: pr, Path: "/src/push", Outcome: core.AuditOK, ResponseID: "pushed", Version: "pushed"},
		{RunID: run.ID, At: t0, Agent: run.Agent, Subject: pr, Path: "/src/push", Outcome: core.AuditRefused, ResponseID: "refused", Version: "refused"},
		{RunID: run.ID, At: t0, Agent: run.Agent, Subject: pr, Path: "/forge/repos/x", Outcome: core.AuditOK, ResponseID: "other"},
	} {
		if err := s.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	for sha, want := range map[string]bool{"pushed": true, "refused": false, "other": false, "": false} {
		if got, err := s.Produced(ctx, pr, sha); err != nil || got != want {
			t.Errorf("Produced(%q) = %v, %v", sha, got, err)
		}
	}
	if got, _ := s.Produced(ctx, adaptertest.Key(adaptertest.KindItem, prRepo+"#7"), "pushed"); got {
		t.Error("Produced matched another subject")
	}
}

func TestFailedRunsSince(t *testing.T) {
	s, _ := open(t)
	for i, r := range []*core.Run{
		{Status: core.RunFailed, EndedAt: t0.Add(-2 * time.Hour)}, // too old
		{Status: core.RunFailed, EndedAt: t0},
		{Status: core.RunSucceeded, EndedAt: t0},
		{Status: core.RunFailed, EndedAt: t0.Add(time.Minute)},
	} {
		r.Agent, r.Subject, r.CreatedAt = "pr-fixer", pr, t0.Add(time.Duration(i))
		if err := s.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.FailedRunsSince(ctx, t0.Add(-time.Hour))
	if err != nil || len(got) != 2 || got[0].ID != 4 || got[1].ID != 2 {
		t.Errorf("FailedRunsSince = %v, %v", got, err)
	}
}

func TestScriptKeys(t *testing.T) {
	s, _ := open(t)
	if _, _, err := s.GetScriptKey(ctx, "pr-assigner", "emails"); err != ErrNotFound {
		t.Fatalf("unset key: %v", err)
	}
	for i, v := range []string{`{"a":1}`, `{"a":2}`} {
		if err := s.PutScriptKey(ctx, "pr-assigner", "emails", []byte(v), t0.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	if v, at, err := s.GetScriptKey(ctx, "pr-assigner", "emails"); err != nil || string(v) != `{"a":2}` || !at.Equal(t0.Add(time.Minute)) {
		t.Errorf("GetScriptKey = %s %v %v", v, at, err)
	}
	if _, _, err := s.GetScriptKey(ctx, "pr-ci-approver", "emails"); err != ErrNotFound {
		t.Errorf("another agent's key: %v", err)
	}
	if err := s.PutScriptKey(ctx, "pr-assigner", "x", []byte("{"), t0); err == nil {
		t.Error("stored invalid JSON")
	}
}

func TestEndsToApply(t *testing.T) {
	s, _ := open(t)
	mk := func(st core.RunStatus) *core.Run {
		r := &core.Run{Agent: "pr-reviewer", Subject: pr, Trigger: "new_code", Status: st, CreatedAt: t0}
		if err := s.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		return r
	}
	ended, applied := mk(core.RunSucceeded), mk(core.RunSucceeded)
	mk(core.RunFailed)
	mk(core.RunRunning)
	if err := s.MarkEndApplied(ctx, applied.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.EndsToApply(ctx)
	if err != nil || len(got) != 1 || got[0].ID != ended.ID {
		t.Errorf("EndsToApply = %v, %v", got, err)
	}
}
