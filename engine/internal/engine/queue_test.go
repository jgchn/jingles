package engine

import (
	"slices"
	"strings"
	"testing"
)

// The queue on the fake adapter: first sight starts a run per item up to
// limits.agent_jobs, a subject runs one run at a time, a change while it runs
// queues behind it, and a change takes a free slot before a first sight.
func TestQueueKeepsOneRunPerSubjectWithinTheCap(t *testing.T) {
	h := newHarness(t, func(cfg *string, _ map[string]string) {
		*cfg = strings.Replace(*cfg, "agent_jobs: 8", "agent_jobs: 2", 1)
	})
	for _, id := range []string{"a", "b", "c"} {
		h.src.set(id, "v1")
	}
	h.step()
	want := map[string][]string{
		"a": {"first_sight/running/v1"}, "b": {"first_sight/running/v1"}, "c": {"first_sight/queued/v1"},
	}
	check := func(when string) {
		t.Helper()
		for id, w := range want {
			if got := h.summary(id); !slices.Equal(got, w) {
				t.Errorf("%s: runs on %s = %q, want %q", when, id, got, w)
			}
		}
	}
	check("at first sight")

	// A new version of a running item queues behind its run.
	h.src.set("a", "v2")
	h.step()
	want["a"] = append(want["a"], "changed/queued/v2")
	check("on a change while running")

	// a's end frees its subject and a slot: a's change takes the slot before c,
	// queued earlier at first sight.
	h.finish("a", "DONE")
	want["a"] = []string{"first_sight/succeeded/v1", "changed/running/v2"}
	check("after a's end")

	h.finish("b", "DONE")
	want["b"] = []string{"first_sight/succeeded/v1"}
	want["c"] = []string{"first_sight/running/v1"}
	check("after b's end")
}
