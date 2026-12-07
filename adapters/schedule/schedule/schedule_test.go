package schedule

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

func TestDue(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	at := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, ny) }
	tests := []struct {
		name, cron string
		catchUp    time.Duration
		now        time.Time
		want       string // the slot's wall time, "" for none
	}{
		{"on the minute", "0 8 * * *", time.Hour, at(2026, 12, 5, 8, 0), "2026-12-05T08:00"},
		{"inside catch_up", "0 8 * * *", 3 * time.Hour, at(2026, 12, 5, 10, 59), "2026-12-05T08:00"},
		{"past catch_up", "0 8 * * *", 3 * time.Hour, at(2026, 12, 5, 11, 1), ""},
		{"before the first slot", "0 8 * * *", 3 * time.Hour, at(2026, 12, 5, 7, 59), ""},
		{"only the newest missed slot", "0 * * * *", 3 * time.Hour, at(2026, 12, 5, 10, 30), "2026-12-05T10:00"},
		{"8am after spring forward", "0 8 * * *", time.Hour, at(2026, 3, 8, 8, 5), "2026-03-08T08:00"},
		{"8am after fall back", "0 8 * * *", time.Hour, at(2026, 11, 1, 8, 5), "2026-11-01T08:00"},
		{"a time spring forward skips", "30 2 * * *", 2 * time.Hour, at(2026, 3, 8, 3, 45), ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			spec, err := Parse(tt.cron, "America/New_York", tt.catchUp)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if slot, ok := spec.Due(tt.now); ok {
				got = slot.In(ny).Format(wallLayout)
			}
			if got != tt.want {
				t.Errorf("Due(%s) = %q, want %q", tt.now, got, tt.want)
			}
		})
	}
}

// Across the fall-back night 1:00 to 2:00 happens twice; polling every minute
// through it must yield each wall-clock slot once, so each runs once.
func TestFallBackRunsEachSlotOnce(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	for _, tt := range []struct {
		cron string
		want []string
	}{
		{"0 * * * *", hourly(9)},
		{"30 1 * * *", []string{"digest@2026-11-01T01:30"}},
		{"0 8 * * *", []string{"digest@2026-11-01T08:00"}},
	} {
		opts, err := Options(KindSlot, time.Minute, map[string]any{OptSchedule: tt.cron, OptTZ: "America/New_York"})
		if err != nil {
			t.Fatal(err)
		}
		w := adapter.Watch{Kind: KindSlot, Agents: map[string]adapter.Grant{"digest": {}},
			Options: map[string]any{"digest": opts}, Last: map[core.SubjectKey]core.Snapshot{}}
		var keys []string
		for now := time.Date(2026, 11, 1, 0, 0, 0, 0, ny); now.Before(time.Date(2026, 11, 1, 9, 0, 0, 0, ny)); now = now.Add(time.Minute) {
			w.Now = now
			changes, err := Source{}.Poll(context.Background(), w)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range changes {
				// A first sight is a run: it is what the core queues.
				if c.New.Open() && c.Old == nil && !slices.Contains(keys, c.Key.ID) {
					keys = append(keys, c.Key.ID)
				} else if c.New.Open() && c.Old == nil {
					t.Errorf("%s: slot %s seen anew at %s", tt.cron, c.Key, now)
				}
				if c.New.Open() {
					w.Last[c.Key] = c.New
				} else {
					delete(w.Last, c.Key)
				}
			}
		}
		if !slices.Equal(keys, tt.want) {
			t.Errorf("%s: slots %q, want %q", tt.cron, keys, tt.want)
		}
	}
}

// hourly is digest's slots on the fall-back day from midnight to hour n-1: n
// slots, though n+1 hours pass.
func hourly(n int) []string {
	var out []string
	for h := range n {
		out = append(out, fmt.Sprintf("digest@2026-11-01T%02d:00", h))
	}
	return out
}

// Options are checked as an agent file gives them (YAML read as JSON) and come
// back as strings, so they cross the wire unchanged.
func TestOptions(t *testing.T) {
	got, err := Options(KindSlot, time.Minute, map[string]any{OptSchedule: "0 8 * * *", OptTZ: "UTC"})
	want := map[string]any{OptSchedule: "0 8 * * *", OptTZ: "UTC", OptCatchUp: "1h0m0s"}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("defaults: %v, %v", got, err)
	}
	if got, err := Options(KindSlot, time.Minute, map[string]any{OptSchedule: "0 8 * * *", OptTZ: "UTC", OptCatchUp: float64(7200)}); err != nil || got[OptCatchUp] != "2h0m0s" {
		t.Errorf("catch_up in seconds: %v, %v", got, err)
	}
	if got, err := Options(KindSlot, time.Minute, map[string]any{OptSchedule: "0 8 * * *", OptTZ: "UTC", OptCatchUp: "2h"}); err != nil || got[OptCatchUp] != "2h0m0s" {
		t.Errorf("catch_up as written: %v, %v", got, err)
	}
	for _, tt := range []struct {
		name string
		o    map[string]any
		want []string
	}{
		{"bad cron and tz", map[string]any{OptSchedule: "0 8 * *", OptTZ: "EST"}, []string{"want 5 cron fields", "an IANA time zone"}},
		{"cron with seconds", map[string]any{OptSchedule: "0 0 8 * * *", OptTZ: "UTC"}, []string{"want 5 cron fields"}},
		{"unknown tz", map[string]any{OptSchedule: "0 8 * * *", OptTZ: "Mars/Olympus"}, []string{"unknown time zone"}},
		{"no tz", map[string]any{OptSchedule: "0 8 * * *"}, []string{"tz is required"}},
		{"under every", map[string]any{OptSchedule: "0 8 * * *", OptTZ: "UTC", OptCatchUp: "1m"}, []string{"catch_up (1m0s) must be at least every (5m0s)"}},
		{"unknown option", map[string]any{OptSchedule: "0 8 * * *", OptTZ: "UTC", "cron": "x"}, []string{"cron: not an option"}},
		{"not a duration", map[string]any{OptSchedule: "0 8 * * *", OptTZ: "UTC", OptCatchUp: true}, []string{"catch_up: want a duration"}},
	} {
		_, err := Options(KindSlot, 5*time.Minute, tt.o)
		for _, w := range tt.want {
			if err == nil || !strings.Contains(err.Error(), w) {
				t.Errorf("%s: err = %v, want it to mention %q", tt.name, err, w)
			}
		}
	}
}
