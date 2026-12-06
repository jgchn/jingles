package engine

import (
	"strings"
	"testing"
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
