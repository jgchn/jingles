package engine

import (
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/internal/core"
)

// withScripts adds the shipped script agents to the harness's agent files.
func withScripts(_ *string, files map[string]string) {
	for _, f := range []string{"pr-assigner.md", "assigner.py", "pr-ci-approver.md", "ci_approver.py"} {
		files[f] = shipped(f)
	}
}

func TestPingsCarryTheDetail(t *testing.T) {
	t.Run("a script agent's ping", func(t *testing.T) {
		h := newHarness(t, withScripts)
		h.gh.set(pr(1, heldRun))
		h.step()
		r := h.running(1)
		if r.Agent != "pr-ci-approver" {
			t.Fatalf("running %s", r.Agent)
		}
		h.finish(1, "NEEDS_LOOK", "Needs your look: It changes what CI runs (Makefile).")
		if len(h.pings.sent) != 1 {
			t.Fatalf("pings = %+v", h.pings.sent)
		}
		p := h.pings.sent[0]
		want := ":bell: ci_needs_look (pr-ci-approver) on inference-sim#1 Fix it (@alice): Needs your look: It changes what CI runs (Makefile)."
		if p.Kind != "ci_needs_look" || p.Text != want || p.URL != "https://github.com/"+repo+"/pull/1" {
			t.Errorf("ping = %+v", p)
		}
	})

	t.Run("a failure alert on an issue links the issue", func(t *testing.T) {
		h := newHarness(t)
		h.gh.setIssue(issue(5))
		h.step()
		h.finish(5, "", "")
		a := h.alerts.sent[len(h.alerts.sent)-1]
		if a.Kind != "run_failed" || a.URL != "https://github.com/"+repo+"/issues/5" {
			t.Errorf("alert = %+v", a)
		}
	})

	t.Run("a failure alert says what the run said", func(t *testing.T) {
		h := newHarness(t)
		h.gh.set(pr(1, checks(green)))
		h.step()
		r := h.running(1)
		h.writeResult(r.ID, core.RunResult{Detail: "the model is down", Error: "assigner.py exited 1"})
		h.l.phase[r.ID] = core.JobFailed
		h.e.Step(h.ctx)
		if a := h.alerts.sent[len(h.alerts.sent)-1]; !strings.Contains(a.Text, "assigner.py exited 1 (the model is down)") {
			t.Errorf("alert = %q", a.Text)
		}
	})
}
