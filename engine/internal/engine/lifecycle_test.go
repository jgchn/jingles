package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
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

	t.Run("a launch error of one run skips it with backoff, then fails it", func(t *testing.T) {
		h := newHarness(t)
		h.l.failFor[1] = errors.New("run 1: building the Job: bad image")
		h.gh.set(pr(1, checks(green)))
		h.gh.set(pr(2, checks(green)))
		h.step()
		h.wantRuns(1, "reviewer/first_sight/queued/a")
		h.wantRuns(2, "reviewer/first_sight/running/a")
		h.clock.Advance(LaunchBackoff / 2)
		h.e.Step(h.ctx)
		if got := len(h.l.tried); got != 2 {
			t.Errorf("tried %v during the backoff", h.l.tried)
		}
		for range MaxLaunches - 1 {
			h.clock.Advance(LaunchBackoff)
			h.e.Step(h.ctx)
		}
		h.wantRuns(1, "reviewer/first_sight/failed/a")
		if r := h.runs(1)[0]; !strings.Contains(r.Error, "bad image") || r.TokenHash != "" {
			t.Errorf("run = %+v", r)
		}
		if !slices.Contains(h.alerts.kinds(), "run_failed") {
			t.Errorf("alerts = %q", h.alerts.kinds())
		}
	})

	t.Run("a cluster-wide launch error stops the pass", func(t *testing.T) {
		h := newHarness(t)
		h.l.failNext = apierrors.NewForbidden(schema.GroupResource{Resource: "jobs"}, "run-1", errors.New("quota"))
		h.gh.set(pr(1, checks(green)))
		h.gh.set(pr(2, checks(green)))
		h.step()
		if !slices.Equal(h.l.tried, []int{1}) {
			t.Errorf("tried %v after a refusal", h.l.tried)
		}
		h.step()
		h.wantRuns(1, "reviewer/first_sight/running/a")
		h.wantRuns(2, "reviewer/first_sight/running/a")
	})

	t.Run("the mirror syncs before a checkout run, and a failed sync keeps it queued", func(t *testing.T) {
		// test_mirror_synced_before_start_and_failure_keeps_queued
		h := newHarness(t)
		var synced []string
		fail := true
		h.deps.SyncMirror = func(_ context.Context, k core.SubjectKey) error {
			r := github.RefOf(k).Repo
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
			started = append(started, fmt.Sprintf("#%d/%s", github.RefOf(spec.Run.Subject).Number, spec.Run.Trigger))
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

	t.Run("review delivery ticks once per watch interval", func(t *testing.T) {
		h := newHarness(t)
		reviews := &countingBuiltin{}
		h.deps.Reviews = reviews
		h.e = New(h.deps)
		for range 24 { // two minutes of Ticks
			h.e.Step(h.ctx)
			h.clock.Advance(Tick)
		}
		if reviews.ticks != 2 {
			t.Errorf("%d review ticks in two minutes", reviews.ticks)
		}
	})

	t.Run("startup carries out an end a crash cut short, and only that", func(t *testing.T) {
		h := newHarness(t)
		h.gh.set(pr(1, mine, checks(green)))
		h.gh.set(pr(2, mine, checks(green)))
		h.step()
		h.finish(1, "CONTINUE", "")
		h.finish(1, "DONE", "")
		// #2's run was recorded as ended, then the controller died.
		r := h.running(2)
		r.Status, r.EndState, r.EndedAt = core.RunSucceeded, "CONTINUE", h.clock.Now()
		if err := h.st.UpdateRun(h.ctx, r); err != nil {
			t.Fatal(err)
		}
		h.e = New(h.deps)
		if err := h.e.Start(h.ctx); err != nil {
			t.Fatal(err)
		}
		h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a")
		h.wantRuns(2, "reviewer/first_sight/succeeded/a", "fixer/next/queued/a")
		if err := h.e.Start(h.ctx); err != nil {
			t.Fatal(err)
		}
		h.wantRuns(2, "reviewer/first_sight/succeeded/a", "fixer/next/queued/a")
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
