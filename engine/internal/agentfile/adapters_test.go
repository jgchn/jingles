package agentfile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
)

// testAdapters are a fake adapter, so these tests need no real one, and a
// made-up built-in source named by a shorthand option, as the controller hears
// them.
var testAdapters = sync.OnceValue(func() Adapters {
	reg, _ := loopback.Registry(adaptertest.Info(), chimes())
	return reg
})

// chimeOptions are the options the chimes source takes. It resolves none of
// them: it returns them as given.
var chimeOptions = []string{"chime", "zone", "late"}

// chimes is a built-in source of ticks whose agent files name it by its chime
// option; each tick is due once.
func chimes() adapter.Info {
	return adapter.Info{
		Name:         "chimes",
		Capabilities: []adapter.Capability{adapter.CapSource},
		Kinds: []adapter.KindSchema{{Kind: "tick", Fields: map[string]adapter.Type{
			"kind": adapter.String, "at": adapter.Timestamp, "version": adapter.String,
		}}},
		Builtin:   true,
		Shorthand: &adapter.Shorthand{Option: "chime", Kind: "tick", FirstSight: true, NoTriggers: true},
		Options: func(_ core.SubjectKind, _ time.Duration, options map[string]any) (map[string]any, error) {
			var errs []error
			for _, k := range slices.Sorted(maps.Keys(options)) {
				if !slices.Contains(chimeOptions, k) {
					errs = append(errs, fmt.Errorf("%s: not an option of the chimes", k))
				}
			}
			return options, errors.Join(errs...)
		},
		Open: func(context.Context, adapter.Connection) (any, error) {
			return nil, errors.New("the chimes open nothing")
		},
	}
}
