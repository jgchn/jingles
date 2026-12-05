// Package schedule is the built-in schedule source: each due slot of an agent's
// cron is a subject, schedule/slot/<agent>@<local time>, which runs once. It has
// no connection in config.yaml, since it reaches nothing outside and needs no
// secret.
package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/core"
)

// Name is the source's name and its subjects' origin.
const Name = "schedule"

// KindSlot is the one kind of subject the schedule emits.
const KindSlot core.SubjectKind = "slot"

// TypeSlot is a slot snapshot's type in the store.
const TypeSlot = "schedule.slot"

const (
	// DefaultCatchUp is how late a slot may still run when catch_up is unset.
	DefaultCatchUp = time.Hour
	// MaxCatchUp bounds catch_up, which bounds the slots Due walks each poll.
	MaxCatchUp = 7 * 24 * time.Hour
	// wallLayout is a slot's local time in its key: minutes are cron's finest
	// unit, and leaving out the offset makes the two 1:30s of a fall-back night
	// one slot, so it runs once.
	wallLayout = "2006-01-02T15:04"
)

// Slot is the CEL schema of a slot's snapshot (Snapshot.CEL).
var Slot = adapter.KindSchema{Kind: KindSlot, Fields: map[string]adapter.Type{
	"kind":      adapter.String,
	"agent":     adapter.String,
	"slot":      adapter.Timestamp,
	"tz":        adapter.String,
	"version":   adapter.String,
	"state":     adapter.String,
	"closed_at": adapter.Timestamp,
}}

func init() {
	adapter.Register(adapter.Info{
		Name:         Name,
		Capabilities: []adapter.Capability{adapter.CapSource},
		Kinds:        []adapter.KindSchema{Slot},
		Builtin:      true,
		Open:         func(context.Context, adapter.Connection) (any, error) { return Source{}, nil },
	})
	core.RegisterSnapshot(TypeSlot, func(b []byte) (core.Snapshot, error) {
		var s Snapshot
		err := json.Unmarshal(b, &s)
		return &s, err
	})
}

// Spec is an agent file's schedule: a 5-field cron read in a time zone, and how
// late a missed slot may still run.
type Spec struct {
	Cron    string
	TZ      string
	CatchUp time.Duration
	loc     *time.Location
	sched   *cron.SpecSchedule
}

var parser = cron.NewParser(cron.Minute | cron.Hour | cron.Dom | cron.Month | cron.Dow)

// Parse checks a schedule. tz is an IANA name (America/New_York, not EST), so
// daylight saving keeps 8am at 8am.
func Parse(expr, tz string, catchUp time.Duration) (*Spec, error) {
	var errs []error
	if strings.Contains(expr, "TZ=") {
		errs = append(errs, errors.New("schedule: the time zone goes in tz:, not the cron"))
	}
	sched, err := parser.Parse(expr)
	if err != nil {
		errs = append(errs, fmt.Errorf("schedule: want 5 cron fields: %w", err))
	}
	var loc *time.Location
	switch {
	case tz == "":
		errs = append(errs, errors.New("tz is required: an IANA time zone such as America/New_York"))
	case tz != "UTC" && !strings.Contains(tz, "/"):
		// EST and the like load, but stay on standard time all year.
		errs = append(errs, fmt.Errorf("tz %q: want an IANA time zone such as America/New_York, or UTC", tz))
	default:
		if loc, err = time.LoadLocation(tz); err != nil {
			errs = append(errs, fmt.Errorf("tz: %w", err))
		}
	}
	if catchUp <= 0 || catchUp > MaxCatchUp {
		errs = append(errs, fmt.Errorf("catch_up must be more than 0 and at most %s", MaxCatchUp))
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	spec := sched.(*cron.SpecSchedule)
	spec.Location = loc
	return &Spec{Cron: expr, TZ: tz, CatchUp: catchUp, loc: loc, sched: spec}, nil
}

// Due is the most recent slot at or before now that is still within catch_up of
// now; false when there is none. Older slots are never replayed: after downtime
// only the newest missed slot runs.
func (s *Spec) Due(now time.Time) (time.Time, bool) {
	var due time.Time
	for t := s.sched.Next(now.Add(-s.CatchUp)); !t.IsZero() && !t.After(now); t = s.sched.Next(t) {
		due = t
	}
	return due, !due.IsZero()
}

// Snapshot is one slot. Its ID is the agent and the slot's local time, unique
// per agent even for a sub-daily cron.
type Snapshot struct {
	Agent string    `json:"agent"`
	At    time.Time `json:"at"`
	TZ    string    `json:"tz"`
	Wall  string    `json:"wall"` // At in TZ, as wallLayout
	// ClosedAt is when the slot was past its catch-up window with its run (if
	// any) final, or stopped being watched; zero while it is open.
	ClosedAt time.Time `json:"closed_at,omitzero"`
}

func (s *Snapshot) Key() core.SubjectKey {
	return core.SubjectKey{Origin: Name, Kind: KindSlot, ID: s.Agent + "@" + s.Wall}
}
func (s *Snapshot) Type() string          { return TypeSlot }
func (s *Snapshot) Version() string       { return s.Wall }
func (s *Snapshot) ActivityAt() time.Time { return time.Time{} }
func (s *Snapshot) Open() bool            { return s.ClosedAt.IsZero() }
func (s *Snapshot) ClosedTime() time.Time { return s.ClosedAt }
func (s *Snapshot) Label() string         { return s.Agent + " " + s.Wall + " " + s.TZ }
func (s *Snapshot) URL() string           { return "" }
func (s *Snapshot) Scope() string         { return s.Agent }

func (s *Snapshot) CEL() map[string]any {
	state := "open"
	if !s.Open() {
		state = "closed"
	}
	return map[string]any{
		"kind": string(KindSlot), "agent": s.Agent, "slot": s.At.UTC(), "tz": s.TZ,
		"version": s.Wall, "state": state, "closed_at": s.ClosedAt.UTC(),
	}
}

// Source is the schedule's adapter.Source.
type Source struct{}

var _ adapter.Source = Source{}

func (Source) Kinds() []adapter.KindSchema { return []adapter.KindSchema{Slot} }

// Poll reports each watching agent's due slot, open, and closes every other slot
// in Last once its run is final (Unfinished): the window decides only whether a
// slot is queued, and a run held past it by the global cap or a retry still
// runs. The store's open slots stay few, and retention forgets the rest. Whether a due slot has run is the core's
// to tell from the store (a slot's first sight queues its run), so a restart
// does not run it again.
func (Source) Poll(_ context.Context, w adapter.Watch) ([]adapter.Change, error) {
	now := w.Now
	if now.IsZero() {
		now = time.Now()
	}
	var out []adapter.Change
	var errs []error
	due := map[core.SubjectKey]bool{}
	for _, agent := range slices.Sorted(maps.Keys(w.Agents)) {
		spec, ok := w.Options[agent].(*Spec)
		if !ok {
			errs = append(errs, fmt.Errorf("schedule: agent %s has no schedule", agent))
			continue
		}
		at, ok := spec.Due(now)
		if !ok {
			continue
		}
		snap := &Snapshot{Agent: agent, At: at, TZ: spec.TZ, Wall: at.In(spec.loc).Format(wallLayout)}
		k := snap.Key()
		due[k] = true
		out = append(out, adapter.Change{Key: k, Old: w.Last[k], New: snap, Agents: []string{agent}})
	}
	for _, k := range slices.SortedFunc(maps.Keys(w.Last), func(a, b core.SubjectKey) int { return strings.Compare(a.String(), b.String()) }) {
		last, ok := w.Last[k].(*Snapshot)
		// A slot kept open is not reported, so it is never first seen past its
		// window.
		if due[k] || !ok || (w.Unfinished != nil && w.Unfinished(k)) {
			continue
		}
		closed := *last
		closed.ClosedAt = now
		var agents []string
		if _, watching := w.Agents[last.Agent]; watching {
			agents = []string{last.Agent}
		}
		out = append(out, adapter.Change{Key: k, Old: last, New: &closed, Agents: agents})
	}
	return out, errors.Join(errs...)
}
