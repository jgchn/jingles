package engine

import "testing"

// The fake adapter has a Source and nothing else: no Workspace.
func TestRunWithoutWorkspaceGetsNoMountsOrWorktree(t *testing.T) {
	h := newHarness(t)
	h.src.set("i1", "v1")
	h.step()
	if len(h.l.launched) != 1 {
		t.Fatalf("launched %d runs, want the item's", len(h.l.launched))
	}
	if spec := h.l.launched[0]; spec.Run.Subject != itemKey("i1") || len(spec.Mounts) != 0 || len(spec.Env) != 0 {
		t.Errorf("launched %v with mounts %v and env %v", spec.Run.Subject, spec.Mounts, spec.Env)
	}
}
