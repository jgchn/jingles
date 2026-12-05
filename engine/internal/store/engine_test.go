package store

import (
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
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

func TestRepoSnapshots(t *testing.T) {
	s, _ := open(t)
	for _, snap := range []core.Snapshot{
		&core.PR{Repo: pr.Repo, Number: 2, HeadSHA: "b", State: "open"},
		&core.PR{Repo: pr.Repo, Number: 1, HeadSHA: "a", State: "open"},
		&core.PR{Repo: pr.Repo, Number: 5, HeadSHA: "e", State: "closed"},
		&core.Issue{Repo: pr.Repo, Number: 3, State: "open"},
		&core.Issue{Repo: pr.Repo, Number: 6, State: "closed"},
		&core.PR{Repo: "o/other", Number: 4, State: "open"},
	} {
		if err := s.PutSubject(ctx, snap, t0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := s.RepoSnapshots(ctx, pr.Repo, core.KindPR)
	if err != nil || len(got) != 2 || got[0].Version() != "a" || got[1].Version() != "b" {
		t.Errorf("RepoSnapshots = %v, %v", got, err)
	}
	if got, err := s.RepoSnapshots(ctx, pr.Repo, core.KindIssue); err != nil || len(got) != 1 || got[0].Key().Number != 3 {
		t.Errorf("RepoSnapshots of issues = %v, %v", got, err)
	}
}

func TestWatchedSince(t *testing.T) {
	s, _ := open(t)
	for i, want := range []time.Time{t0, t0} {
		if got, err := s.WatchedSince(ctx, "issue-reviewer", pr.Repo, t0.Add(time.Duration(i)*time.Hour)); err != nil || !got.Equal(want) {
			t.Errorf("WatchedSince #%d = %v, %v", i, got, err)
		}
	}
	if got, _ := s.WatchedSince(ctx, "issue-implementer", pr.Repo, t0.Add(time.Hour)); !got.Equal(t0.Add(time.Hour)) {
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

func TestPushedBy(t *testing.T) {
	s, _ := open(t)
	run := &core.Run{Agent: "pr-fixer", Kind: core.KindPR, Subject: pr, Status: core.RunRunning, CreatedAt: t0}
	if err := s.CreateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	for _, e := range []*core.AuditEntry{
		{RunID: run.ID, At: t0, Agent: run.Agent, Subject: pr, Path: core.ProxyPushPath, Outcome: core.AuditOK, ResponseID: "pushed"},
		{RunID: run.ID, At: t0, Agent: run.Agent, Subject: pr, Path: core.ProxyPushPath, Outcome: core.AuditRefused, ResponseID: "refused"},
		{RunID: run.ID, At: t0, Agent: run.Agent, Subject: pr, Path: "/github/repos/x", Outcome: core.AuditOK, ResponseID: "other"},
	} {
		if err := s.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	for sha, want := range map[string]bool{"pushed": true, "refused": false, "other": false, "": false} {
		if got, err := s.PushedBy(ctx, pr, sha); err != nil || got != want {
			t.Errorf("PushedBy(%q) = %v, %v", sha, got, err)
		}
	}
	if got, _ := s.PushedBy(ctx, core.SubjectKey{Repo: pr.Repo, Number: 7}, "pushed"); got {
		t.Error("PushedBy matched another subject")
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
		r.Agent, r.Kind, r.Subject, r.CreatedAt = "pr-fixer", core.KindPR, pr, t0.Add(time.Duration(i))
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
		r := &core.Run{Agent: "pr-reviewer", Kind: core.KindPR, Subject: pr, Trigger: "new_code", Status: st, CreatedAt: t0}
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
