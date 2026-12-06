// Package enginetest runs the schedule adapter behind the engine loop
// (engine/harness): a due slot runs once, across restarts, and closes after
// its window.
package enginetest

import (
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/schedule/schedule"
	"github.com/jgchn/jingles/engine/harness"
)

// The digest runs only with an entry under agents, though it calls no action.
const cfgYAML = `
owner: jgchn
connections:
  schedule: { adapter: schedule }
llm: { base_url: "http://litellm" }
images: { agent: agent-img, sandbox: sandbox-img }
limits: { agent_jobs: 8 }
agents:
  digest:
    schedule: { read: [] }
`

// harness.T0 is 10:00 in New York; the digest is due daily at 10:00 there.
func newHarness(t *testing.T) *harness.Harness {
	return harness.New(t, harness.Options{
		Infos: []adapter.Info{schedule.Info}, ConfigYAML: cfgYAML,
		Files: map[string]string{
			"digest.md": `---
kind: agent
name: digest
runtime: script
run: digest.py
source: { schedule: "0 10 * * *", tz: America/New_York, catch_up: 3h }
result_line: STATUS
ends:
  DONE: {}
---
`,
			"digest.py": "print('STATUS: DONE')\n",
		},
	})
}

var slotKey = core.SubjectKey{Origin: "schedule", Kind: "slot", ID: "digest@2026-12-04T10:00"}

func slotRuns(h *harness.Harness) []*core.Run {
	h.T.Helper()
	runs, err := h.Store().SubjectRuns(h.Ctx, slotKey, "", 100)
	if err != nil {
		h.T.Fatal(err)
	}
	return runs
}

func slotOpen(h *harness.Harness) bool {
	h.T.Helper()
	snap, err := h.Store().GetSubject(h.Ctx, slotKey)
	if err != nil {
		h.T.Fatal(err)
	}
	return snap.Open()
}

func TestScheduleRunsADueSlotOnce(t *testing.T) {
	h := newHarness(t)
	for range 5 {
		h.Step()
	}
	runs := slotRuns(h)
	if len(runs) != 1 || runs[0].Agent != "digest" || runs[0].Version != "2026-12-04T10:00" {
		t.Fatalf("runs on the slot = %+v, want one digest run", runs)
	}
	if l := h.Launched(); len(l) != 1 || len(l[0].Mounts) != 0 {
		t.Fatalf("launched %d runs, want one with no mounts", len(l))
	}
	h.WriteResult(runs[0].ID, core.RunResult{EndState: "DONE"})
	h.Launcher.Phases[runs[0].ID] = core.JobSucceeded
	h.Step()

	// A restart reads the store, not memory: the slot is not run again.
	h.Restart()
	for range 3 {
		h.Step()
	}
	if runs := slotRuns(h); len(runs) != 1 || runs[0].Status != core.RunSucceeded {
		t.Fatalf("after a restart the slot has runs %+v, want its one succeeded run", runs)
	}

	// Past catch_up, with its run final, the slot closes, so retention can
	// forget it.
	h.At(harness.T0, 3*time.Hour+time.Minute)
	if slotOpen(h) {
		t.Fatal("slot open after its window; want closed")
	}
}

// The window decides only whether a slot is queued: a run the global cap holds
// past it still starts, and the slot closes once the run is final.
func TestScheduleRunHeldPastItsWindowStillRuns(t *testing.T) {
	h := newHarness(t)
	h.Raw().Limits.AgentJobs = 0
	h.Step()
	h.At(harness.T0, 4*time.Hour)
	if runs := slotRuns(h); len(runs) != 1 || runs[0].Status != core.RunQueued {
		t.Fatalf("runs past the window = %+v, want one still queued", runs)
	}
	h.Raw().Limits.AgentJobs = 8
	h.Step()
	runs := slotRuns(h)
	if len(runs) != 1 || runs[0].Status != core.RunRunning {
		t.Fatalf("runs once the cap frees = %+v, want one running", runs)
	}
	if !slotOpen(h) {
		t.Fatal("slot closed under its run; want open")
	}
	h.Finish(runs[0].ID, core.RunResult{EndState: "DONE"})
	h.Step()
	if slotOpen(h) {
		t.Fatal("slot open after its run; want closed")
	}
}
