package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// fake is the adapter the engine's own tests run on: a Source of items and
// nothing else (no Workspace, end actions, or baseline), so they exercise the
// generic rules without any real adapter. A real adapter's scenarios run in its
// own enginetest module (adapters/<name>/enginetest).
const fake = "fake"

// fakeInfo is the fake adapter, which the harness opens with its own source.
var fakeInfo = adapter.Info{
	Name: fake, Capabilities: []adapter.Capability{adapter.CapSource},
	Kinds: []adapter.KindSchema{{Kind: "item", Fields: map[string]adapter.Type{
		"state": adapter.String, "version": adapter.String,
	}}},
}

func init() {
	core.RegisterSnapshot("fake.item", func(b []byte) (core.Snapshot, error) {
		var it item
		err := json.Unmarshal(b, &it)
		return &it, err
	})
}

// item is the fake adapter's subject: an ID, a version, and when it closed.
type item struct {
	ID       string
	Ver      string
	ClosedAt time.Time
}

func (it *item) Key() core.SubjectKey  { return core.SubjectKey{Origin: fake, Kind: "item", ID: it.ID} }
func (it *item) Type() string          { return "fake.item" }
func (it *item) Version() string       { return it.Ver }
func (it *item) ActivityAt() time.Time { return time.Time{} }
func (it *item) Open() bool            { return it.ClosedAt.IsZero() }
func (it *item) ClosedTime() time.Time { return it.ClosedAt }
func (it *item) Label() string         { return it.ID }
func (it *item) URL() string           { return "" }
func (it *item) Scope() string         { return "all" }
func (it *item) Author() string        { return "" }
func (it *item) CEL() map[string]any {
	state := "open"
	if !it.Open() {
		state = "closed"
	}
	return map[string]any{"state": state, "version": it.Ver}
}

// itemKey is the key of item id.
func itemKey(id string) core.SubjectKey { return (&item{ID: id}).Key() }

// fakeSource lists its items, in ID order, to every watching agent, and
// counts its polls. It refuses a Last that is not its own type, as an
// adapter's code would.
type fakeSource struct {
	items  map[string]*item
	polls  int
	closed []core.SubjectKey // the last poll's Watch.Closed
	// stall, when set, runs first in each Poll; a Poll it answers false for
	// returns nothing.
	stall func(ctx context.Context) bool
	// changedOnly reports only items new or of a new version since Last, and
	// those in Refresh, as a source with a cheap listing does.
	changedOnly bool
}

func newFakeSource() *fakeSource { return &fakeSource{items: map[string]*item{}} }

// set adds or replaces item id at version ver.
func (s *fakeSource) set(id, ver string) { s.items[id] = &item{ID: id, Ver: ver} }

func (*fakeSource) Kinds() []adapter.KindSchema { return fakeInfo.Kinds }

func (s *fakeSource) Poll(ctx context.Context, w adapter.Watch) ([]adapter.Change, error) {
	if s.stall != nil && !s.stall(ctx) {
		return nil, nil
	}
	s.polls++
	s.closed = slices.SortedFunc(maps.Keys(w.Closed), func(a, b core.SubjectKey) int { return strings.Compare(a.String(), b.String()) })
	for k, snap := range w.Last {
		if _, ok := snap.(*item); !ok {
			return nil, fmt.Errorf("Last of %s is not the fake's own type", k)
		}
	}
	agents := slices.Sorted(maps.Keys(w.Agents))
	if w.Listed != nil {
		w.Listed("all", agents)
	}
	var out []adapter.Change
	for _, id := range slices.Sorted(maps.Keys(s.items)) {
		it := *s.items[id]
		if last, ok := w.Last[it.Key()]; s.changedOnly && ok && last.Version() == it.Ver && !slices.Contains(w.Refresh, it.Key()) {
			continue
		}
		out = append(out, adapter.Change{Key: it.Key(), Old: w.Last[it.Key()], New: &it, Agents: agents})
	}
	return out, nil
}
