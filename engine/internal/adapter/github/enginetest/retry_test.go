package enginetest

import (
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/engine"
)

func TestRetries(t *testing.T) {
	t.Run("a failed run reruns with backoff, then stops", func(t *testing.T) {
		h := newHarness(t)
		h.gh.set(pr(1, checks(green)))
		h.step()
		h.finish(1, "", "") // no VERDICT line: failed
		if a := h.alerts.sent[len(h.alerts.sent)-1]; !strings.Contains(a.Text, "retrying in 5m0s") {
			t.Errorf("alert = %q", a.Text)
		}
		for i, wait := range engine.RetryBackoff {
			h.clock.Advance(wait - 2*time.Minute)
			h.e.Step(h.ctx)
			if got := len(h.runs(1)); got != i+1 {
				t.Fatalf("failure %d: %d runs before the backoff is over", i+1, got)
			}
			h.clock.Advance(2 * time.Minute)
			h.e.Step(h.ctx) // queued and started
			r := h.running(1)
			if r.Trigger != "first_sight" || r.Version != shaA {
				t.Errorf("retry = %+v", r)
			}
			h.finish(1, "", "")
		}
		if a := h.alerts.sent[len(h.alerts.sent)-1]; !strings.Contains(a.Text, "4 failures in a row") {
			t.Errorf("last alert = %q", a.Text)
		}
		h.clock.Advance(3 * time.Hour)
		h.e.Step(h.ctx)
		if got := len(h.runs(1)); got != 4 {
			t.Errorf("%d runs after giving up", got)
		}
	})

	// Today's Python asked a script's question again every poll; after the
	// backoff a script keeps retrying hourly, and says so once a day.
	t.Run("a script keeps retrying hourly after the backoff", func(t *testing.T) {
		h := newHarness(t, withScripts)
		h.gh.set(pr(1, notRequested, checks(green)))
		h.step()
		if r := h.running(1); r.Agent != "pr-assigner" {
			t.Fatalf("running %s", r.Agent)
		}
		failures := func() int {
			n := 0
			for _, k := range h.alerts.kinds() {
				if k == "run_failed" {
					n++
				}
			}
			return n
		}
		h.finish(1, "", "")
		for _, wait := range engine.RetryBackoff {
			h.clock.Advance(wait)
			h.e.Step(h.ctx)
			h.finish(1, "", "")
		}
		if a := h.alerts.sent[len(h.alerts.sent)-1]; failures() != 4 || !strings.Contains(a.Text, "retrying every 1h0m0s") {
			t.Errorf("%d failure alerts, last %q", failures(), a.Text)
		}
		for range 3 {
			n := len(h.runs(1))
			h.clock.Advance(engine.RetryEvery - time.Minute)
			h.e.Step(h.ctx)
			if len(h.runs(1)) != n {
				t.Fatalf("retried before the hour: %q", h.summary(1))
			}
			h.clock.Advance(time.Minute)
			h.e.Step(h.ctx)
			h.finish(1, "", "")
		}
		if got := len(h.runs(1)); got != 7 || failures() != 4 {
			t.Errorf("%d runs, %d failure alerts in the same day", got, failures())
		}
		h.clock.Advance(24 * time.Hour)
		h.e.Step(h.ctx)
		h.finish(1, "", "")
		if failures() != 5 {
			t.Errorf("%d failure alerts the next day", failures())
		}
	})

	t.Run("a success ends the retries", func(t *testing.T) {
		h := newHarness(t)
		h.gh.set(pr(1, checks(green)))
		h.step()
		h.finish(1, "", "")
		h.clock.Advance(engine.RetryBackoff[0])
		h.e.Step(h.ctx)
		h.finish(1, "READY", "")
		h.clock.Advance(3 * time.Hour)
		h.e.Step(h.ctx)
		h.wantRuns(1, "reviewer/first_sight/failed/a", "reviewer/first_sight/succeeded/a")
	})

	t.Run("a new head is the triggers', not the retry's", func(t *testing.T) {
		h := newHarness(t)
		h.gh.set(pr(1, checks(green)))
		h.step()
		h.finish(1, "", "")
		h.gh.set(pr(1, head(shaB), checks(pending)))
		h.step()
		h.clock.Advance(time.Hour)
		h.e.Step(h.ctx)
		h.wantRuns(1, "reviewer/first_sight/failed/a") // held for B's CI
		h.gh.quietly(pr(1, head(shaB), checks(green)))
		h.step()
		h.wantRuns(1, "reviewer/first_sight/failed/a", "reviewer/new_code/running/b")
	})

	t.Run("a closed subject is not retried", func(t *testing.T) {
		h := newHarness(t)
		h.gh.set(pr(1, checks(green)))
		h.step()
		h.finish(1, "", "")
		h.gh.set(pr(1, checks(green), state("closed")))
		h.step()
		h.clock.Advance(time.Hour)
		h.e.Step(h.ctx)
		h.wantRuns(1, "reviewer/first_sight/failed/a")
	})
}
