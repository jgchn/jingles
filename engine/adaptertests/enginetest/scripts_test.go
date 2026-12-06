package enginetest

import (
	"slices"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/engine/adaptertests/shipped"
	"github.com/jgchn/jingles/engine/internal/config"
)

// Scenarios for what the shipped script agents' files declare.
func TestShippedScriptAgents(t *testing.T) {
	t.Run("the assigner waits for auto posting", func(t *testing.T) {
		h := newHarness(t, withScripts, managed("{ default: manual }"))
		h.gh.set(pr(1, notRequested, checks(green)))
		h.step()
		h.step()
		h.wantRuns(1)
		if st := h.agentSubject("pr-assigner", 1); st.HoldTrigger != "first_sight" {
			t.Errorf("hold = %+v", st)
		}
		// The next day: posting goes auto by a config change.
		cfg, err := config.Parse(shipped.Config(t, strings.ReplaceAll(testConfigYAML, "DATADIR", h.dataDir)))
		if err != nil {
			t.Fatal(err)
		}
		h.cfg = cfg
		h.step()
		h.wantRuns(1, "assigner/first_sight/running/a")
	})

	// tests/test_handoff.py: a READY self-review of the implementer's draft, with
	// green CI and no conflict, hands it to people, in place of the ready ping. The
	// undraft runs CI again, so the reviewer looks again once that CI passes.
	t.Run("a READY of the implementer's draft hands it off", func(t *testing.T) {
		h := newHarness(t)
		draft := func(opts ...prOpt) *ghclient.PR {
			return pr(5, append([]prOpt{mine, checks(green), func(p *ghclient.PR) {
				p.Draft, p.HeadRef, p.HeadRepo = true, "jingles/issue-4", repo
			}}, opts...)...)
		}
		h.gh.set(draft())
		h.step()
		h.finish(5, "READY", "clean")
		h.step() // the ready ping of a draft goes; pr-handoff starts
		h.wantRuns(5, "reviewer/first_sight/succeeded/a", "handoff/ready/running/a")
		h.finish(5, "READY_FOR_REVIEW", "Marked the draft PR ready for review and requested @erin.")
		ready := func(p *ghclient.PR) { p.Draft = false }
		h.gh.set(draft(ready, checks(pending)))
		h.step()
		h.step() // held for the CI the undraft started
		h.wantRuns(5, "reviewer/first_sight/succeeded/a", "handoff/ready/succeeded/a")
		if got := h.pings.kinds(); !slices.Equal(got, []string{"handed_off"}) || !strings.Contains(h.pings.sent[0].Text, "requested @erin") {
			t.Errorf("pings = %+v", h.pings.sent)
		}
		h.gh.quietly(draft(ready, checks(green)))
		h.step()
		h.wantRuns(5, "reviewer/first_sight/succeeded/a", "handoff/ready/succeeded/a", "reviewer/new_code/running/a")
		h.finish(5, "READY", "")
		h.step() // now the ready ping
		if got := h.pings.kinds(); !slices.Equal(got, []string{"handed_off", "ready"}) {
			t.Errorf("pings = %q", got)
		}

		// Not my other PRs, drafts included: a READY of one pings as ever.
		h.gh.set(pr(6, mine, checks(green), func(p *ghclient.PR) { p.Draft = true }))
		h.step()
		h.finish(6, "READY", "")
		h.step()
		h.wantRuns(6, "reviewer/first_sight/succeeded/a")
		if got := h.pings.kinds(); !slices.Equal(got, []string{"handed_off", "ready", "ready"}) {
			t.Errorf("pings = %q", got)
		}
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
