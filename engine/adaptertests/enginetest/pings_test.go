package enginetest

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/engine"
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

// test_ping_never_raises: a ping the sink cannot deliver is logged, and the others
// still go out.
func TestAPingThatFailsDoesNotStopTheOthers(t *testing.T) {
	h := newHarness(t)
	sink := &failingFor{n: 1}
	h.deps.Pings = sink
	h.e = engine.New(h.deps)
	h.gh.set(pr(1, mine, checks(green)))
	h.gh.set(pr(2, mine, checks(green)))
	h.step()
	h.finish(1, "REJECT", "duplicate")
	h.finish(2, "REJECT", "duplicate")
	h.step()
	if len(sink.sent) != 1 || ghclient.RefOf(*sink.sent[0].Subject).Number != 2 {
		t.Errorf("sent = %+v", sink.sent)
	}
	if pending, _ := h.st.PendingPings(h.ctx); len(pending) != 0 {
		t.Errorf("pings left pending: %+v", pending)
	}
}

// A ping whose sink's connection is unavailable (its adapter not up yet) waits,
// and goes out once the connection is back.
func TestAPingWaitsForTheSinksConnection(t *testing.T) {
	h := newHarness(t)
	sink := &downFor{steps: 1}
	h.deps.Pings = sink
	h.e = engine.New(h.deps)
	h.gh.set(pr(1, mine, checks(green)))
	h.step()
	h.finish(1, "REJECT", "duplicate")
	if len(sink.sent) != 0 || sink.tries != 1 {
		t.Fatalf("tries = %d, sent = %+v", sink.tries, sink.sent)
	}
	if pending, _ := h.st.PendingPings(h.ctx); len(pending) != 1 {
		t.Fatalf("pending = %+v", pending)
	}
	h.step()
	if len(sink.sent) != 1 || sink.sent[0].Kind != engine.PingRejected {
		t.Errorf("sent = %+v", sink.sent)
	}
	h.step()
	if len(sink.sent) != 1 {
		t.Errorf("sent again: %+v", sink.sent)
	}
}

// downFor answers as an unavailable connection for its first `steps` sends.
type downFor struct {
	steps, tries int
	sent         []core.Alert
}

func (d *downFor) Send(_ context.Context, a core.Alert) error {
	if d.tries++; d.tries <= d.steps {
		return fmt.Errorf("connection slack-alerts: %w: not reachable", engadapter.ErrUnavailable)
	}
	d.sent = append(d.sent, a)
	return nil
}

// failingFor fails every ping about #n and records the rest.
type failingFor struct {
	n    int
	sent []core.Alert
}

func (f *failingFor) Send(_ context.Context, a core.Alert) error {
	if a.Subject != nil && ghclient.RefOf(*a.Subject).Number == f.n {
		return errors.New("the sink is down")
	}
	f.sent = append(f.sent, a)
	return nil
}
