// Package builtintest has stand-ins for the built-in adapters, jingles and
// schedule, for the engine's own tests: every config has their connections,
// but their code is in their own modules (adapters/), which the engine does
// not link. A stand-in reports what the real one reports of itself (name,
// capabilities, kinds, actions) and opens nothing. Tests of the real ones
// with the engine are in engine/adaptertests. Only tests import it.
package builtintest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// Jingles stands in for the jingles adapter: an API of two reads of the
// engine's own data.
func Jingles() adapter.Info {
	spec := adapter.ActionSpec{Read: true, Target: "engine"}
	return adapter.Info{
		Name:         "jingles",
		Capabilities: []adapter.Capability{adapter.CapAPI},
		Builtin:      true,
		Actions: func(adapter.Definitions) (adapter.Vocabulary, error) {
			return adapter.Vocabulary{Actions: map[string]adapter.ActionSpec{
				"jingles.runs.read": spec, "jingles.audit.read": spec,
			}}, nil
		},
		Open: func(context.Context, adapter.Connection) (any, error) {
			return nil, errors.New("the jingles stand-in opens nothing")
		},
	}
}

// ScheduleOptions are the options the schedule stand-in takes. It resolves
// none of them: it returns them as given.
var ScheduleOptions = []string{"schedule", "tz", "catch_up"}

// Schedule stands in for the schedule adapter: a source of slots whose agent
// files name it by its schedule option.
func Schedule() adapter.Info {
	return adapter.Info{
		Name:         "schedule",
		Capabilities: []adapter.Capability{adapter.CapSource},
		Kinds: []adapter.KindSchema{{Kind: "slot", Fields: map[string]adapter.Type{
			"kind": adapter.String, "agent": adapter.String, "slot": adapter.Timestamp, "tz": adapter.String,
			"version": adapter.String, "state": adapter.String, "closed_at": adapter.Timestamp,
		}}},
		Builtin: true,
		Options: func(_ core.SubjectKind, _ time.Duration, options map[string]any) (map[string]any, error) {
			var errs []error
			for _, k := range slices.Sorted(maps.Keys(options)) {
				if !slices.Contains(ScheduleOptions, k) {
					errs = append(errs, fmt.Errorf("%s: not an option of the schedule", k))
				}
			}
			return options, errors.Join(errs...)
		},
		Open: func(context.Context, adapter.Connection) (any, error) {
			return nil, errors.New("the schedule stand-in opens nothing")
		},
	}
}

// Infos are both stand-ins.
func Infos() []adapter.Info { return []adapter.Info{Jingles(), Schedule()} }
