package schedule_test

import (
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/conformance"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/schedule/schedule"
)

// The schedule has no outside system: its mock connection is the clock, which
// each poll's Watch.Now sets.
func TestConformance(t *testing.T) {
	opts, err := schedule.Options(schedule.KindSlot, time.Minute, map[string]any{"schedule": "0 9 * * *", "tz": "America/New_York"})
	if err != nil {
		t.Fatal(err)
	}
	ny, _ := time.LoadLocation("America/New_York")
	watch := func(now time.Time, unfinished bool) adapter.Watch {
		return adapter.Watch{
			Kind: schedule.KindSlot, Now: now,
			Agents:     map[string]adapter.Grant{"nightly": {Agent: "nightly"}},
			Options:    map[string]any{"nightly": opts},
			Unfinished: func(core.SubjectKey) bool { return unfinished },
		}
	}
	due := time.Date(2026, 12, 5, 9, 10, 0, 0, ny)
	one := func(t *testing.T, changes []adapter.Change, open bool) {
		t.Helper()
		if len(changes) != 1 || changes[0].New.Open() != open || changes[0].Key.ID != "nightly@2026-12-05T09:00" {
			t.Errorf("want nightly's 9:00 slot, open %v; got %+v", open, changes)
		}
	}
	conformance.Run(t, conformance.Config{
		Info:       schedule.Info,
		Connection: adapter.Connection{Name: schedule.Name},
		Polls: []conformance.Poll{
			{Name: "nothing due", Watch: watch(due.Add(-time.Hour), false),
				Check: func(t *testing.T, first, second []adapter.Change) {
					if len(first)+len(second) != 0 {
						t.Errorf("slots before 9:00: %+v %+v", first, second)
					}
				}},
			{Name: "due", Watch: watch(due, false), Refresh: true,
				Check: func(t *testing.T, first, second []adapter.Change) { one(t, first, true); one(t, second, true) }},
			{Name: "closed past its window", Watch: watch(due, false), Later: 2 * time.Hour,
				Check: func(t *testing.T, first, second []adapter.Change) { one(t, first, true); one(t, second, false) }},
			{Name: "kept open while its run is unfinished", Watch: watch(due, true), Later: 2 * time.Hour,
				Check: func(t *testing.T, first, second []adapter.Change) {
					one(t, first, true)
					if len(second) != 0 {
						t.Errorf("a slot with an unfinished run changed: %+v", second)
					}
				}},
		},
	})
}
