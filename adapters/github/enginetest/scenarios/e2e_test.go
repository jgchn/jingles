package scenarios

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/harness"
)

// TestEndToEnd ports tests/test_e2e.py's loop on fakes: my PR appears, the
// reviewer runs once CI is green and says CONTINUE, the fixer pushes, the reviewer
// runs again once the push's CI is green and says READY, and I get one ping.
func TestEndToEnd(t *testing.T) {
	h := newHarness(t)
	// The fake pods: each agent's run ends as its script says, the way
	// jingles-agent-run writes ResultFile.
	scripts := map[string][]func(r *core.Run) core.RunResult{
		"pr-reviewer": {
			func(*core.Run) core.RunResult {
				return core.RunResult{ResultLine: "VERDICT: CONTINUE", EndState: "CONTINUE", CostUSD: 1}
			},
			func(*core.Run) core.RunResult {
				return core.RunResult{ResultLine: "VERDICT: READY", EndState: "READY", CostUSD: 1}
			},
		},
		"pr-fixer": {
			func(r *core.Run) core.RunResult {
				h.pushed(shaB)(r)
				return core.RunResult{ResultLine: "STATUS: CONTINUE", EndState: "CONTINUE", CostUSD: 2}
			},
		},
	}
	pods := func() {
		for _, r := range h.runs(1) {
			if r.Status != core.RunRunning || h.Launcher.Phases[r.ID] != core.JobRunning {
				continue
			}
			script := scripts[r.Agent][0]
			scripts[r.Agent] = scripts[r.Agent][1:]
			h.WriteResult(r.ID, script(r))
			h.Launcher.Phases[r.ID] = core.JobSucceeded
		}
	}
	cycle := func() {
		h.step()
		pods()
	}

	h.gh.set(pr(1, mine, checks(pending), mergeable("MERGEABLE")))
	cycle()
	h.wantRuns(1) // held for CI
	h.gh.quietly(pr(1, mine, checks(green)))
	cycle() // the reviewer runs and says CONTINUE
	cycle() // the fixer runs and pushes B
	cycle() // the reviewer's hold moves to B
	h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a")
	h.gh.set(pr(1, mine, head(shaB), checks(pending)))
	cycle()
	h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a")
	h.gh.quietly(pr(1, mine, head(shaB), checks(green)))
	cycle() // the reviewer runs on B and says READY
	cycle()
	h.wantRuns(1, "reviewer/first_sight/succeeded/a", "fixer/next/succeeded/a", "reviewer/next/succeeded/b")
	if got := h.Pings.Kinds(); !slices.Equal(got, []string{"ready"}) {
		t.Errorf("pings = %q", got)
	}
	for i := 0; i < 3; i++ {
		cycle()
	}
	if len(h.runs(1)) != 3 || len(h.Pings.Sent()) != 1 {
		t.Errorf("more happened after READY: %q, %d pings", h.summary(1), len(h.Pings.Sent()))
	}

	// What each pod was given.
	fixer := h.Launcher.Launched[1]
	if fixer.Run.Agent != "pr-fixer" || fixer.Checkout != core.CheckoutWrite || !fixer.Sandbox {
		t.Errorf("fixer launch = %+v", fixer)
	}
	second := h.runs(1)[2]
	var rc core.RunContext
	b, err := os.ReadFile(filepath.Join(h.RunDir(second.ID), core.RunContextFile))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &rc); err != nil {
		t.Fatal(err)
	}
	if rc.Trigger != harness.TriggerNext || rc.Version != shaB || rc.LastVersion != shaA || rc.Vars["posting"] != "auto" {
		t.Errorf("second review's context = %+v", rc)
	}
	if rc.Config["owner"] != owner || rc.Config["limits"].(map[string]any)["stale_after"] != float64(48*3600) {
		t.Errorf("the context's config = %v", rc.Config)
	}
	if _, ok := rc.Config["agents"]; ok {
		t.Error("the context's config carries grants")
	}
	if len(h.Alerts.Sent()) != 0 {
		t.Errorf("alerts = %+v", h.Alerts.Sent())
	}
}
