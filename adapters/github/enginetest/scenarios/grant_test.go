package scenarios

import (
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/harness"
)

func TestRenderGrant(t *testing.T) {
	h := newHarness(t)
	got := harness.RenderGrant(h.Config(), "pr-fixer", "github")
	for _, want := range []string{"Subjects: subject.author == me", "Repos: inference-sim/inference-sim", "pr.push (at most 20 per run)"} {
		if !strings.Contains(got, want) {
			t.Errorf("grant lacks %q:\n%s", want, got)
		}
	}
	if got := harness.RenderGrant(h.Config(), "nobody", "github"); !strings.Contains(got, "No grant") {
		t.Errorf("no grant = %q", got)
	}
}
