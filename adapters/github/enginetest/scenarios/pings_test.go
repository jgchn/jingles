package scenarios

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/engine/harness"
)

// withScripts adds the shipped script agents to the harness's agent files.
func withScripts(_ *string, files map[string]string) {
	for _, f := range []string{"pr-assigner.md", "assigner.py", "pr-ci-approver.md", "ci_approver.py"} {
		files[f] = agentFile(f)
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
		if len(h.Pings.Sent()) != 1 {
			t.Fatalf("pings = %+v", h.Pings.Sent())
		}
		p := h.Pings.Sent()[0]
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
		a := h.Alerts.Sent()[len(h.Alerts.Sent())-1]
		if a.Kind != "run_failed" || a.URL != "https://github.com/"+repo+"/issues/5" {
			t.Errorf("alert = %+v", a)
		}
	})

	t.Run("a failure alert says what the run said", func(t *testing.T) {
		h := newHarness(t)
		h.gh.set(pr(1, checks(green)))
		h.step()
		r := h.running(1)
		h.WriteResult(r.ID, core.RunResult{Detail: "the model is down", Error: "assigner.py exited 1"})
		h.Launcher.Phases[r.ID] = core.JobFailed
		h.StepNow()
		if a := h.Alerts.Sent()[len(h.Alerts.Sent())-1]; !strings.Contains(a.Text, "assigner.py exited 1 (the model is down)") {
			t.Errorf("alert = %q", a.Text)
		}
	})
}

// The reviewer's obsolete ping (after_close: true) is about the close its run
// made, so it goes out once the PR is closed; a rejected ping on a closed PR is
// dropped.
func TestAnAfterClosePingOutlivesTheClose(t *testing.T) {
	for _, tc := range []struct {
		end, kind string
		sent      bool
	}{
		{"OBSOLETE", "obsolete", true},
		{"REJECT", "rejected", false},
	} {
		t.Run(tc.end, func(t *testing.T) {
			h := newHarness(t)
			h.gh.set(pr(1, mine, checks(green)))
			h.step()
			if r := h.running(1); r.Agent != "pr-reviewer" {
				t.Fatalf("running %s", r.Agent)
			}
			h.gh.set(pr(1, mine, checks(green), state("closed")))
			h.step()
			h.finish(1, tc.end, "#2897 removed what it changes")
			h.step()
			sent := h.Pings.Sent()
			if !tc.sent {
				if len(sent) != 0 {
					t.Errorf("sent = %+v", sent)
				}
				return
			}
			want := ":wastebasket: pr-reviewer closed inference-sim#1 Fix it as obsolete: #2897 removed what it changes."
			if len(sent) != 1 || sent[0].Kind != tc.kind || sent[0].Text != want {
				t.Errorf("sent = %+v", sent)
			}
		})
	}
}

// test_ping_never_raises: a ping the sink cannot deliver is logged, and the others
// still go out.
func TestAPingThatFailsDoesNotStopTheOthers(t *testing.T) {
	h := newHarness(t)
	h.Pings.Fail = func(a core.Alert) error {
		if a.Subject != nil && ghclient.RefOf(*a.Subject).Number == 1 {
			return errors.New("the sink is down")
		}
		return nil
	}
	h.gh.set(pr(1, mine, checks(green)))
	h.gh.set(pr(2, mine, checks(green)))
	h.step()
	h.finish(1, "REJECT", "duplicate")
	h.finish(2, "REJECT", "duplicate")
	h.step()
	if sent := h.Pings.Sent(); len(sent) != 1 || ghclient.RefOf(*sent[0].Subject).Number != 2 {
		t.Errorf("sent = %+v", sent)
	}
	if pending, _ := h.Store().PendingPings(h.Ctx); len(pending) != 0 {
		t.Errorf("pings left pending: %+v", pending)
	}
}

// A ping whose sink's connection is unavailable (its adapter not up yet) waits,
// and goes out once the connection is back.
func TestAPingWaitsForTheSinksConnection(t *testing.T) {
	h := newHarness(t)
	tries := 0
	h.Pings.Fail = func(core.Alert) error {
		if tries++; tries <= 1 {
			return fmt.Errorf("connection slack-alerts: %w: not reachable", harness.ErrUnavailable)
		}
		return nil
	}
	h.gh.set(pr(1, mine, checks(green)))
	h.step()
	h.finish(1, "REJECT", "duplicate")
	if len(h.Pings.Sent()) != 0 || tries != 1 {
		t.Fatalf("tries = %d, sent = %+v", tries, h.Pings.Sent())
	}
	if pending, _ := h.Store().PendingPings(h.Ctx); len(pending) != 1 {
		t.Fatalf("pending = %+v", pending)
	}
	h.step()
	if len(h.Pings.Sent()) != 1 || h.Pings.Sent()[0].Kind != "rejected" {
		t.Errorf("sent = %+v", h.Pings.Sent())
	}
	h.step()
	if len(h.Pings.Sent()) != 1 {
		t.Errorf("sent again: %+v", h.Pings.Sent())
	}
}
