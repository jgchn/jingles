package engine

import (
	"strings"
	"testing"
	"time"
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
		for i, wait := range RetryBackoff {
			h.clock.Advance(wait - 2*time.Minute)
			h.e.Step(h.ctx)
			if got := len(h.runs(1)); got != i+1 {
				t.Fatalf("failure %d: %d runs before the backoff is over", i+1, got)
			}
			h.clock.Advance(2 * time.Minute)
			h.e.Step(h.ctx) // queued and started
			r := h.running(1)
			if r.Trigger != "first_sight" || r.HeadSHA != shaA {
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

	t.Run("a success ends the retries", func(t *testing.T) {
		h := newHarness(t)
		h.gh.set(pr(1, checks(green)))
		h.step()
		h.finish(1, "", "")
		h.clock.Advance(RetryBackoff[0])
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
