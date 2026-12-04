package engine

import (
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/internal/config"
)

// Scenarios for what the shipped script agents' files declare.
func TestShippedScriptAgents(t *testing.T) {
	t.Run("the assigner waits for auto posting", func(t *testing.T) {
		h := newHarness(t, withScripts, managed("{ my_prs: manual, others_prs: manual }"))
		h.gh.set(pr(1, notRequested, checks(green)))
		h.step()
		h.step()
		h.wantRuns(1)
		if st := h.agentSubject("pr-assigner", 1); st.HoldTrigger != "first_sight" {
			t.Errorf("hold = %+v", st)
		}
		// The next day: posting goes auto by a config change.
		cfg, err := config.Parse(withGrants(t, strings.ReplaceAll(testConfigYAML, "DATADIR", h.dataDir)))
		if err != nil {
			t.Fatal(err)
		}
		h.cfg = cfg
		h.step()
		h.wantRuns(1, "assigner/first_sight/running/a")
	})

	t.Run("the CI approver looks again when I approve its runs on GitHub", func(t *testing.T) {
		h := newHarness(t, withScripts)
		h.gh.set(pr(1, heldRun))
		h.step()
		h.finish(1, "LOOKS_SAFE", "Looks safe: docs.")
		h.gh.quietly(pr(1, checks(pending)))
		h.step()
		h.wantRuns(1, "ci-approver/first_sight/succeeded/a", "ci-approver/released/running/a")
		h.finish(1, "NOT_CANDIDATE", "Its CI was approved on GitHub.")

		// Not after its own approval.
		h.gh.set(pr(2, heldRun))
		h.step()
		h.finish(2, "APPROVED", "Docs only.")
		h.gh.quietly(pr(2, checks(pending)))
		h.step()
		h.wantRuns(2, "ci-approver/first_sight/succeeded/a")
	})
}
