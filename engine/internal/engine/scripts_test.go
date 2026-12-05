package engine

import (
	"slices"
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
)

// readyIfNotHandedOff gives pr-reviewer.md's READY the if: that leaves the
// implementer's draft to pr-handoff (handoff.py's is_jingles_draft), until the
// shipped file carries it; once it does, this changes nothing.
func readyIfNotHandedOff(_ *string, files map[string]string) {
	files["pr-reviewer.md"] = strings.Replace(files["pr-reviewer.md"],
		"  READY: { ping: ready, if: subject.author == me }   # a draft gets none\n",
		`  READY:
    ping: ready
    if: >
      subject.author == me && !(subject.draft && config.issues.hand_off &&
      subject.head_repo == subject.repo && subject.head_ref.matches('^jingles/issue-[1-9][0-9]*$'))
`, 1)
}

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

	// tests/test_handoff.py: a READY self-review of the implementer's draft, with
	// green CI and no conflict, hands it to people, in place of the ready ping, and
	// the undraft that follows is no new review.
	t.Run("a READY of the implementer's draft hands it off", func(t *testing.T) {
		h := newHarness(t, readyIfNotHandedOff)
		draft := func(opts ...prOpt) *core.PR {
			return pr(5, append([]prOpt{mine, checks(green), func(p *core.PR) {
				p.Draft, p.HeadRef, p.HeadRepo = true, "jingles/issue-4", repo
			}}, opts...)...)
		}
		h.gh.set(draft())
		h.step()
		h.finish(5, "READY", "clean")
		h.step() // the ready ping of a draft goes; pr-handoff starts
		h.wantRuns(5, "reviewer/first_sight/succeeded/a", "handoff/ready/running/a")
		h.finish(5, "READY_FOR_REVIEW", "Marked the draft PR ready for review and requested @erin.")
		h.gh.set(draft(func(p *core.PR) { p.Draft = false }))
		h.step()
		h.step()
		h.wantRuns(5, "reviewer/first_sight/succeeded/a", "handoff/ready/succeeded/a")
		if got := h.pings.kinds(); !slices.Equal(got, []string{"handed_off"}) || !strings.Contains(h.pings.sent[0].Text, "requested @erin") {
			t.Errorf("pings = %+v", h.pings.sent)
		}

		// Not my other PRs, drafts included: a READY of one pings as ever.
		h.gh.set(pr(6, mine, checks(green), func(p *core.PR) { p.Draft = true }))
		h.step()
		h.finish(6, "READY", "")
		h.step()
		h.wantRuns(6, "reviewer/first_sight/succeeded/a")
		if got := h.pings.kinds(); !slices.Equal(got, []string{"handed_off", "ready"}) {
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
