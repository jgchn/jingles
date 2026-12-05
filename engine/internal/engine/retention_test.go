package engine

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/k8s"
	"github.com/jgchn/jingles/engine/internal/store"
)

// One retention pass over a seeded store, at the edges of each window: runs/<id>/
// 30d, audit 90d, snapshots past the longest closed_within (the watcher's 14d),
// and agents' state 90d after the close. An active run keeps its dir, its audit,
// and its subject; unsettled audit entries always stay; and the pass runs once a
// day, across restarts too.
func TestRetention(t *testing.T) {
	h := newHarness(t)
	ctx, st, day := h.ctx, h.st, 24*time.Hour
	now := h.clock.Now()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }

	run := func(n int, status core.RunStatus, ended time.Time) *core.Run {
		r := &core.Run{Agent: "watcher", Subject: key(n), Trigger: "changed",
			Status: status, CreatedAt: ago(100 * day), EndedAt: ended}
		if err := st.CreateRun(ctx, r); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(k8s.RunDir(h.dataDir, r.ID), 0o755); err != nil {
			t.Fatal(err)
		}
		return r
	}
	oldRun := run(1, core.RunSucceeded, ago(30*day+time.Minute))
	recent := run(2, core.RunSucceeded, ago(30*day-time.Minute))
	active := run(3, core.RunRunning, time.Time{})
	orphan := filepath.Join(k8s.RunsDir(h.dataDir), "999")
	os.MkdirAll(orphan, 0o755)
	os.Chtimes(orphan, ago(31*day), ago(31*day))

	audit := func(r *core.Run, at time.Time, outcome core.AuditOutcome) *core.AuditEntry {
		e := &core.AuditEntry{RunID: r.ID, At: at, Agent: r.Agent, Subject: r.Subject, Outcome: outcome}
		if err := st.AppendAudit(ctx, e); err != nil {
			t.Fatal(err)
		}
		return e
	}
	gone := audit(oldRun, ago(90*day+time.Minute), core.AuditOK)
	kept := []*core.AuditEntry{
		audit(oldRun, ago(90*day-time.Minute), core.AuditOK),
		audit(oldRun, ago(200*day), core.AuditUnknown), // startup still settles it
		audit(oldRun, ago(200*day), core.AuditPending),
		audit(active, ago(200*day), core.AuditOK),
	}

	// Subjects: open, closed within 14d, closed past 14d, closed past 90d, and
	// closed past 90d with the active run on it.
	closedItem := func(n int, closed time.Duration) {
		p := &item{ID: strconv.Itoa(n), Ver: shaA, ClosedAt: ago(closed)}
		if err := st.PutSubject(ctx, p, now); err != nil {
			t.Fatal(err)
		}
		as := &store.AgentSubject{Agent: "watcher", Subject: key(n), Snapshot: p, FirstSeen: ago(200 * day),
			Rounds: 2, LastVersion: shaA, UpdatedAt: now}
		if err := st.PutAgentSubject(ctx, as); err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecordPing(ctx, "ready", key(n), shaA, ago(closed)); err != nil {
			t.Fatal(err)
		}
	}
	st.PutSubject(ctx, &item{ID: "10", Ver: shaA}, now)
	closedItem(11, 14*day-time.Minute)
	closedItem(12, 14*day+time.Minute)
	closedItem(13, 90*day+time.Minute)
	closedItem(3, 90*day+time.Minute) // the active run's

	h.e.retain(ctx, h.cfg)

	for _, c := range []struct {
		dir  string
		want bool
	}{
		{k8s.RunDir(h.dataDir, oldRun.ID), false}, {orphan, false},
		{k8s.RunDir(h.dataDir, recent.ID), true}, {k8s.RunDir(h.dataDir, active.ID), true},
	} {
		if _, err := os.Stat(c.dir); (err == nil) != c.want {
			t.Errorf("%s exists = %v, want %v", c.dir, err == nil, c.want)
		}
	}
	left := map[int]bool{}
	for _, r := range []*core.Run{oldRun, active} {
		es, _ := st.RunAudit(ctx, r.ID)
		for _, e := range es {
			left[int(r.ID)*100+e.Seq] = true
		}
	}
	if left[int(oldRun.ID)*100+gone.Seq] {
		t.Error("audit past 90d kept")
	}
	for _, e := range kept {
		if !left[int(e.RunID)*100+e.Seq] {
			t.Errorf("audit %+v deleted", e)
		}
	}
	if r, err := st.GetRun(ctx, oldRun.ID); err != nil || r.Status != core.RunSucceeded {
		t.Errorf("runs rows stay: %v, %v", r, err)
	}

	snapshot := func(n int) (shared, agent bool, as *store.AgentSubject) {
		_, err := st.GetSubject(ctx, key(n))
		as, aerr := st.GetAgentSubject(ctx, "watcher", key(n))
		if aerr != nil {
			return err == nil, false, nil
		}
		return err == nil, as.Snapshot != nil, as
	}
	for _, n := range []int{10, 11, 3} {
		if shared, agent, _ := snapshot(n); !shared || (n != 10 && !agent) {
			t.Errorf("#%d: snapshots shared %v, agent %v; want both kept", n, shared, agent)
		}
	}
	if shared, agent, as := snapshot(12); shared || agent || as == nil || as.LastVersion != shaA || as.Rounds != 2 {
		t.Errorf("#12: shared %v, agent %v, state %+v; want the snapshots dropped and last_version and rounds kept", shared, agent, as)
	}
	if _, err := st.GetAgentSubject(ctx, "watcher", key(13)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("#13: agent state past 90d kept: %v", err)
	}
	if first, _ := st.RecordPing(ctx, "ready", key(13), shaA, now); !first {
		t.Error("#13: ping past 90d kept")
	}
	if first, _ := st.RecordPing(ctx, "ready", key(3), shaA, now); first {
		t.Error("#3: the active run's subject lost its ping")
	}

	// Once a day, across restarts: a fresh engine on the same store skips the pass
	// until 24h after the last.
	os.MkdirAll(orphan, 0o755)
	os.Chtimes(orphan, ago(31*day), ago(31*day))
	h.e = New(h.deps)
	h.clock.Advance(RetainEvery - time.Minute)
	h.e.retain(ctx, h.cfg)
	if _, err := os.Stat(orphan); err != nil {
		t.Error("retention ran twice within a day")
	}
	h.clock.Advance(time.Minute)
	h.e.retain(ctx, h.cfg)
	if _, err := os.Stat(orphan); err == nil {
		t.Error("retention did not run a day later")
	}
}

const shaA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func key(n int) core.SubjectKey { return itemKey(strconv.Itoa(n)) }
