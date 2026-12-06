package loadtest

import (
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"slices"
	"strings"
	"testing"
)

// The real config/agents/ directory, as deploy builds the agents ConfigMap from it.
const repoAgentsDir = "../../../config/agents"

// TestRepoAgentsLoad keeps every agent file in the repo valid as the engine reads
// it, its CEL checked against its source kind's schema, and the script agents as
// they run.
func TestRepoAgentsLoad(t *testing.T) {
	s, err := agentfile.LoadDir(repoAgentsDir, testAdapters())
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	for _, p := range s.Problems {
		t.Errorf("%v", p)
	}
	for _, want := range []struct {
		name, run string
		ends      []string
		pings     map[string]string
	}{
		{"pr-assigner", "assigner.py", []string{"ASSIGN", "ERROR", "NOT_CANDIDATE", "SKIP"},
			map[string]string{"ERROR": "assigner_error"}},
		{"pr-ci-approver", "ci_approver.py",
			[]string{"APPROVED", "APPROVE_FAILED", "LOOKS_SAFE", "NEEDS_LOOK", "NOT_CANDIDATE"},
			map[string]string{"LOOKS_SAFE": "ci_looks_safe", "NEEDS_LOOK": "ci_needs_look", "APPROVE_FAILED": "ci_approve_failed"}},
	} {
		a := s.Agents[want.name]
		if a == nil {
			t.Fatalf("%s is not a valid agent", want.name)
		}
		if a.Runtime != core.RuntimeScript || a.Run != want.run || a.Checkout != core.CheckoutRead {
			t.Errorf("%s: runtime %s, run %s, checkout %s", want.name, a.Runtime, a.Run, a.Checkout)
		}
		if a.Source == nil || a.Source.Kind != ghcore.KindPR || a.FirstSight.IsZero() || len(a.Triggers) == 0 {
			t.Errorf("%s: source %+v, triggers %d", want.name, a.Source, len(a.Triggers))
		}
		if got := a.EndStates(); !slices.Equal(got, want.ends) {
			t.Errorf("%s: ends %v, want %v", want.name, got, want.ends)
		}
		for state, end := range a.Ends {
			if end.Ping != want.pings[state] {
				t.Errorf("%s: %s pings %q, want %q", want.name, state, end.Ping, want.pings[state])
			}
		}
		// The body stays the criteria the script sends the model.
		if !strings.HasPrefix(a.Body, "# When a PR") {
			t.Errorf("%s: body starts %q", want.name, a.Body[:min(len(a.Body), 40)])
		}
		if !strings.HasPrefix(s.Files[a.Run], "#!/usr/bin/env python3\n") {
			t.Errorf("%s: %s has no python3 #! line", want.name, a.Run)
		}
	}
	// The digest: a script on the built-in schedule, the first agent with no GitHub subject.
	if a := s.Agents["daily-digest"]; a == nil || a.Runtime != core.RuntimeScript || a.Run != "digest.py" ||
		a.Source == nil || a.Source.Adapter != "schedule" || !slices.Equal(a.EndStates(), []string{"DONE"}) {
		t.Errorf("daily-digest: %+v", a)
	}
}
