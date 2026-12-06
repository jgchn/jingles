package shipped

import (
	"slices"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/adaptertests/all"
	"github.com/jgchn/jingles/engine/harness"
)

const cluster = `
owner: jgchn
connections:
  github:
    adapter: github
    scope: [inference-sim/inference-sim]
llm: { base_url: "http://litellm" }
images: { agent: agent-img, sandbox: sandbox-img }
`

// TestShippedAgentsLoad keeps every shipped agent file valid with every adapter,
// and every shipped grant fitting its agent's source. Each adapter's enginetest
// checks its own part.
func TestShippedAgentsLoad(t *testing.T) {
	set, err := harness.LoadAgentDir(AgentsDir, harness.Adapters(t, all.Infos...))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range set.Problems {
		t.Errorf("%v", p)
	}
	cfg, err := harness.ParseConfig(t, Config(t, cluster), all.Infos...)
	if err != nil {
		t.Fatalf("the shipped config does not load: %v", err)
	}
	for name, a := range set.Agents {
		if a.Source != nil && cfg.Agents[name] != nil {
			if err := cfg.CheckAgent(name, a.Source.Conn(), a.Source.Adapter, a.Source.Kind); err != nil {
				t.Error(err)
			}
		}
	}
	// The digest: a script on the built-in schedule, the first agent with no GitHub subject.
	if a := set.Agents["daily-digest"]; a == nil || a.Runtime != core.RuntimeScript || a.Run != "digest.py" ||
		a.Source == nil || a.Source.Adapter != "schedule" || !slices.Equal(a.EndStates(), []string{"DONE"}) {
		t.Errorf("daily-digest: %+v", a)
	}
}
