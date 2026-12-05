package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

// tests/test_jobs_launcher.py's cases about starting and finishing runs that the
// scenarios leave out.
func TestRunLifecycle(t *testing.T) {
	t.Run("a refused launch keeps the run queued, with an alert", func(t *testing.T) {
		// test_create_failure_keeps_run_queued
		h := newHarness(t)
		h.l.failNext = errors.New("403 forbidden")
		h.gh.set(pr(1, checks(green)))
		h.step()
		h.wantRuns(1, "reviewer/first_sight/queued/a")
		if !slices.Contains(h.alerts.kinds(), "launch") {
			t.Errorf("alerts = %q", h.alerts.kinds())
		}
		h.step()
		h.wantRuns(1, "reviewer/first_sight/running/a")
	})

	t.Run("the mirror syncs before a checkout run, and a failed sync keeps it queued", func(t *testing.T) {
		// test_mirror_synced_before_start_and_failure_keeps_queued
		h := newHarness(t)
		var synced []string
		fail := true
		h.deps.SyncMirror = func(_ context.Context, r string) error {
			synced = append(synced, r)
			if fail {
				return errors.New("fetch failed")
			}
			return nil
		}
		h.e = New(h.deps)
		h.gh.set(pr(1, checks(green)))
		h.step()
		h.wantRuns(1, "reviewer/first_sight/queued/a")
		fail = false
		h.step()
		h.wantRuns(1, "reviewer/first_sight/running/a")
		if !slices.Equal(synced, []string{repo, repo}) || !slices.Contains(h.alerts.kinds(), "github") {
			t.Errorf("synced %q, alerts %q", synced, h.alerts.kinds())
		}
	})

	// test_run_pins_config_at_creation_and_keeps_it_across_syncs,
	// test_run_whose_version_is_gone_repins_current
	for _, gone := range []bool{false, true} {
		name := map[bool]string{false: "a queued run keeps the agents ConfigMap it pinned", true: "a run whose ConfigMap is gone repins the current"}[gone]
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			h.st.SetKV(h.ctx, KVPaused, "true", t0)
			h.gh.set(pr(1, checks(green)))
			h.step()
			h.sets.sets["agents-2"], h.sets.name = h.sets.sets["agents-1"], "agents-2" // a newer deploy
			if gone {
				delete(h.sets.sets, "agents-1") // pruned
			}
			h.st.SetKV(h.ctx, KVPaused, "false", t0)
			h.step()
			want := map[bool]string{false: "agents-1", true: "agents-2"}[gone]
			if r := h.running(1); r.AgentsConfigMap != want {
				t.Errorf("run pinned %s, want %s", r.AgentsConfigMap, want)
			}
		})
	}

	t.Run("PR work starts first, then issue changes, then a backfill in half the slots", func(t *testing.T) {
		// test_queue_serves_pr_runs_then_issue_updates_then_a_capped_backfill
		h := newHarness(t, withConfig("limits: { agent_jobs: 8 }", "limits: { agent_jobs: 4 }"))
		h.st.SetKV(h.ctx, KVPaused, "true", t0)
		for n := 101; n <= 103; n++ {
			h.gh.setIssue(issue(n)) // first sight: issues.backfill
		}
		h.gh.setIssue(issue(104, closed))
		h.gh.set(pr(5, checks(green), state("closed")))
		h.step()
		h.gh.setIssue(issue(104)) // reopened
		h.gh.set(pr(5, checks(green)))
		h.step()
		h.st.SetKV(h.ctx, KVPaused, "false", t0)
		h.step()
		var started []string
		for _, spec := range h.l.launched {
			started = append(started, fmt.Sprintf("#%d/%s", spec.Run.Subject.Number, spec.Run.Trigger))
		}
		if want := []string{"#5/new_code", "#104/reopened", "#101/first_sight", "#102/first_sight"}; !slices.Equal(started, want) {
			t.Errorf("started %q, want %q", started, want)
		}
		h.wantRuns(103, "issue-reviewer/first_sight/queued/-")

		// test_an_update_promotes_a_queued_backfill_run
		h.gh.setIssue(issue(103, commentAt(h.clock.Now())))
		h.step()
		h.wantRuns(103, "issue-reviewer/human/queued/-")
	})

	t.Run("a claude run without a cost alerts once a day", func(t *testing.T) {
		// test_missing_cost_alerts_once_per_day
		h := newHarness(t)
		noCost := func(n int) {
			r := h.running(n)
			h.writeResult(r.ID, core.RunResult{EndState: "READY"})
			h.l.phase[r.ID] = core.JobSucceeded
			h.e.Step(h.ctx)
		}
		count := func() int {
			n := 0
			for _, k := range h.alerts.kinds() {
				if k == "cost_unknown" {
					n++
				}
			}
			return n
		}
		h.gh.set(pr(1, checks(green)))
		h.gh.set(pr(2, checks(green)))
		h.step()
		noCost(1)
		noCost(2)
		if count() != 1 {
			t.Errorf("cost alerts = %d, want 1", count())
		}
		h.clock.Advance(24 * time.Hour)
		h.gh.set(pr(1, head(shaB), checks(green)))
		h.step()
		noCost(1)
		if count() != 2 {
			t.Errorf("cost alerts the next day = %d, want 2", count())
		}
	})
}
