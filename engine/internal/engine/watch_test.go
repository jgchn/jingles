package engine

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
)

// An agent watches its source connection and each connection like it that
// grants it, one watch per connection.
func TestWatchesLikeConnections(t *testing.T) {
	h := newHarness(t, func(cfg *string, _ map[string]string) {
		*cfg = strings.Replace(*cfg, "  fake: { adapter: fake }\n",
			"  fake: { adapter: fake }\n  fake-org: { like: fake }\n  fake-off: { like: fake, agents: [other] }\n", 1)
		*cfg += "  other:\n    fake: { read: [] }\n"
	})
	_, set := h.deps.Agents.Current()
	var got []string
	for _, w := range h.e.watches(h.cfg, set) {
		got = append(got, w.key.conn+"/"+string(w.key.kind))
	}
	if want := "fake/item,fake-org/item"; strings.Join(got, ",") != want {
		t.Errorf("watches = %v, want %s", got, want)
	}
}

// A watch with closed_within passes the stored snapshots of subjects closed that
// recently, so a source that restarted knows which it has seen.
func TestWatchPassesRecentlyClosed(t *testing.T) {
	h := newHarness(t)
	for _, it := range []*item{{ID: "a", ClosedAt: t0.Add(-24 * time.Hour)}, {ID: "b", ClosedAt: t0.Add(-15 * 24 * time.Hour)}, {ID: "c"}} {
		if err := h.st.PutSubject(h.ctx, it, t0); err != nil {
			t.Fatal(err)
		}
	}
	h.step()
	if want := []core.SubjectKey{itemKey("a")}; !slices.Equal(h.src.closed, want) {
		t.Errorf("closed = %v, want %v", h.src.closed, want)
	}
}
