package enginetest

import (
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/engine"
)

// t0 is 10:00 in New York; the digest is due daily at 10:00 there.
func scheduleHarness(t *testing.T) *harness {
	return newHarness(t, func(cfg *string, files map[string]string) {
		*cfg += `
agents:
  digest:
    github: { read: [] }
`
		files["digest.md"] = `---
kind: agent
name: digest
runtime: script
run: digest.py
source: { schedule: "0 10 * * *", tz: America/New_York, catch_up: 3h }
result_line: STATUS
ends:
  DONE: {}
---
`
		files["digest.py"] = "print('STATUS: DONE')\n"
	})
}

var slotKey = core.SubjectKey{Origin: "schedule", Kind: "slot", ID: "digest@2026-12-04T10:00"}

func (h *harness) slotRuns() []*core.Run {
	h.t.Helper()
	runs, err := h.st.SubjectRuns(h.ctx, slotKey, "", 100)
	if err != nil {
		h.t.Fatal(err)
	}
	return runs
}

func TestScheduleRunsADueSlotOnce(t *testing.T) {
	h := scheduleHarness(t)
	for range 5 {
		h.step()
	}
	runs := h.slotRuns()
	if len(runs) != 1 || runs[0].Agent != "digest" || runs[0].Version != "2026-12-04T10:00" {
		t.Fatalf("runs on the slot = %+v, want one digest run", runs)
	}
	if len(h.l.launched) != 1 || len(h.l.launched[0].Mounts) != 0 {
		t.Fatalf("launched %d runs, want one with no mounts", len(h.l.launched))
	}
	h.writeResult(runs[0].ID, core.RunResult{EndState: "DONE"})
	h.l.phase[runs[0].ID] = core.JobSucceeded
	h.step()

	// A restart reads the store, not memory: the slot is not run again.
	h.e = engine.New(h.deps)
	for range 3 {
		h.step()
	}
	if runs := h.slotRuns(); len(runs) != 1 || runs[0].Status != core.RunSucceeded {
		t.Fatalf("after a restart the slot has runs %+v, want its one succeeded run", runs)
	}

	// Past catch_up, with its run final, the slot closes, so retention can
	// forget it.
	h.at(3*time.Hour + time.Minute)
	if snap, err := h.st.GetSubject(h.ctx, slotKey); err != nil || snap.Open() {
		t.Fatalf("slot after its window: %v, %v; want closed", snap, err)
	}
}

// The window decides only whether a slot is queued: a run the global cap holds
// past it still starts, and the slot closes once the run is final.
func TestScheduleRunHeldPastItsWindowStillRuns(t *testing.T) {
	h := scheduleHarness(t)
	h.cfg.Limits.AgentJobs = 0
	h.step()
	h.at(4 * time.Hour)
	if runs := h.slotRuns(); len(runs) != 1 || runs[0].Status != core.RunQueued {
		t.Fatalf("runs past the window = %+v, want one still queued", runs)
	}
	h.cfg.Limits.AgentJobs = 8
	h.step()
	runs := h.slotRuns()
	if len(runs) != 1 || runs[0].Status != core.RunRunning {
		t.Fatalf("runs once the cap frees = %+v, want one running", runs)
	}
	if snap, err := h.st.GetSubject(h.ctx, slotKey); err != nil || !snap.Open() {
		t.Fatalf("slot under its run: %v, %v; want open", snap, err)
	}
	h.writeResult(runs[0].ID, core.RunResult{EndState: "DONE"})
	h.l.phase[runs[0].ID] = core.JobSucceeded
	h.step()
	h.step()
	if snap, err := h.st.GetSubject(h.ctx, slotKey); err != nil || snap.Open() {
		t.Fatalf("slot after its run: %v, %v; want closed", snap, err)
	}
}
