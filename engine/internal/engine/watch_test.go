package engine

import (
	"context"
	"slices"
	"strings"
	"sync/atomic"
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

// followerMD is an agent that runs once the watcher is done with an item's
// version.
const followerMD = `---
kind: agent
name: follower
description: "Follows the watcher."
runtime: claude
tools: Read
source: { connection: fake, kind: item, every: 1m }
triggers:
  after: '"watcher" in ends && ends["watcher"].end == "DONE" && new.version != last_version'
result_line: STATUS
ends:
  DONE: {}
---
Follow the watcher.
`

// A run's end that no change at the source reports still has its subject looked
// at again, so a trigger waiting on that end fires on the next Step.
func TestRunEndTriggersAnotherAgentWithoutAChange(t *testing.T) {
	h := newHarness(t, func(cfg *string, files map[string]string) {
		*cfg += "  follower:\n    fake: { read: [] }\n"
		files["follower.md"] = followerMD
	})
	h.src.changedOnly = true
	h.src.set("a", "v1")
	h.step()
	h.finish("a", "DONE")
	h.step()
	want := []string{"first_sight/succeeded/v1", "after/running/v1"}
	if got := h.summary("a"); !slices.Equal(got, want) {
		t.Errorf("runs on a = %q, want %q", got, want)
	}
}

// The agent whose run ended does not run again on its unchanged subject when it
// is looked at again.
func TestRunEndDoesNotRetriggerItsAgent(t *testing.T) {
	h := newHarness(t)
	h.src.changedOnly = true
	h.src.set("a", "v1")
	h.step()
	h.finish("a", "DONE")
	h.step()
	h.step()
	want := []string{"first_sight/succeeded/v1"}
	if got := h.summary("a"); !slices.Equal(got, want) {
		t.Errorf("runs on a = %q, want %q", got, want)
	}
}

// A slow Poll holds up the other connections' only until its deadline. A source
// that stops when its ctx ends gets what it found back to the engine; one that
// does not is cut off with an alert.
func TestSlowPollStopsAtItsDeadline(t *testing.T) {
	const timeout = 500 * time.Millisecond
	for _, tc := range []struct {
		name  string
		stall func(ctx context.Context) bool
		polls int
		alert bool
	}{
		{"stops when its ctx ends", func(ctx context.Context) bool { <-ctx.Done(); return true }, 2, false},
		{"ignores its ctx", func(context.Context) bool { time.Sleep(3 * timeout); return false }, 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, func(cfg *string, _ map[string]string) {
				*cfg = strings.Replace(*cfg, "  fake: { adapter: fake }\n", "  fake: { adapter: fake }\n  fake-org: { like: fake }\n", 1)
			})
			h.e.pollTimeout = timeout
			h.src.set("a", "v1")
			var calls atomic.Int32
			h.src.stall = func(ctx context.Context) bool { return calls.Add(1) > 1 || tc.stall(ctx) }
			start := time.Now()
			h.step()
			if took := time.Since(start); took > 2*timeout {
				t.Errorf("Step took %s, want under %s", took, 2*timeout)
			}
			if h.src.polls != tc.polls {
				t.Errorf("polls answered = %d, want %d", h.src.polls, tc.polls)
			}
			if got := len(h.alerts.sent) > 0; got != tc.alert {
				t.Errorf("alerts = %v, want any: %v", h.alerts.sent, tc.alert)
			}
			if len(h.runs("a")) == 0 {
				t.Error("no run queued on a")
			}
		})
	}
}
