// Package adaptertest has a fake adapter for the core packages' tests (Info), so
// they load config and agent files and store subjects without a real adapter,
// a fake with every capability (FullInfo), and an in-memory Host, for the
// tests of the adapter RPC and of adapters themselves. Only tests import it.
package adaptertest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// Name is the fake adapter's name, and so the name of its usual connection.
const Name = "fake"

// The fake source's kinds: items, which carry the end action, and notes.
const (
	KindItem core.SubjectKind = "item"
	KindNote core.SubjectKind = "note"
)

// EndClose is the fake's end action, on items, granted by item.close.
const EndClose = Name + ".close"

// Info is the fake adapter: a source of items and notes, with a workspace, that
// opens nothing itself (a test serves it with its own Open).
func Info() adapter.Info {
	return adapter.Info{
		Name:         Name,
		Capabilities: []adapter.Capability{adapter.CapSource, adapter.CapWorkspace},
		Kinds: []adapter.KindSchema{
			{Kind: KindItem, Fields: map[string]adapter.Type{
				"state": adapter.String, "version": adapter.String, "draft": adapter.Bool,
				"author": adapter.String, "mergeable": adapter.String, "requested_ever": adapter.Bool,
				"activity_at": adapter.Timestamp, "last_requested_at": adapter.Timestamp,
				"ci": adapter.Object(map[string]adapter.Type{
					"state": adapter.String, "checks": adapter.ListOf(adapter.String),
				}),
			}},
			{Kind: KindNote, Fields: map[string]adapter.Type{
				"state": adapter.String, "version": adapter.String, "author": adapter.String,
				"activity_at": adapter.Timestamp,
			}},
		},
		EndActions: map[string]adapter.EndAction{EndClose: {Kind: KindItem, Grant: "item.close"}},
		// Settings are taken as written, and any scope.
		Settings: func(s map[string]any, _ []string) (map[string]any, error) {
			if s == nil {
				s = map[string]any{}
			}
			return s, nil
		},
		Actions:   checkActions,
		Reactions: []string{"eyes", "+1"},
	}
}

func init() {
	core.RegisterSnapshot(snapshotType, func(b []byte) (core.Snapshot, error) {
		var s Subject
		err := json.Unmarshal(b, &s)
		return &s, err
	})
}

const snapshotType = "fake.subject"

// checkActions is Info.Actions: an action is {read, target, targets} and a
// scope {target}, all optional, each just what the core checks grants against.
func checkActions(d adapter.Definitions) (adapter.Vocabulary, error) {
	v := adapter.Vocabulary{Actions: map[string]adapter.ActionSpec{}, Scopes: map[string]adapter.ScopeSpec{}}
	var errs []error
	for _, name := range slices.Sorted(maps.Keys(d.Actions)) {
		var a struct {
			Read    bool              `json:"read"`
			Target  string            `json:"target"`
			Targets map[string]string `json:"targets"`
		}
		if err := strict(d.Actions[name], &a); err != nil {
			errs = append(errs, fmt.Errorf("actions.%s: %w", name, err))
			continue
		}
		v.Actions[name] = adapter.ActionSpec{Read: a.Read, Target: a.Target, Targets: a.Targets}
	}
	for _, name := range slices.Sorted(maps.Keys(d.Scopes)) {
		var s struct {
			Target string `json:"target"`
		}
		if err := strict(d.Scopes[name], &s); err != nil {
			errs = append(errs, fmt.Errorf("scopes.%s: %w", name, err))
			continue
		}
		v.Scopes[name] = adapter.ScopeSpec{Target: s.Target}
	}
	return v, errors.Join(errs...)
}

func strict(js json.RawMessage, v any) error {
	d := json.NewDecoder(bytes.NewReader(js))
	d.DisallowUnknownFields()
	return d.Decode(v)
}

// Key is the key of the subject id of kind on the fake connection.
func Key(kind core.SubjectKind, id string) core.SubjectKey {
	return core.SubjectKey{Origin: Name, Kind: kind, ID: id}
}

// Subject is the fake source's snapshot: an item or a note.
type Subject struct {
	Origin   string `json:",omitempty"` // Name when empty
	Kind     core.SubjectKind
	ID       string
	Ver      string
	By       string `json:"Author,omitempty"` // Author()
	Labels   []string
	ClosedAt time.Time
}

func (s *Subject) Key() core.SubjectKey {
	k := Key(s.Kind, s.ID)
	if s.Origin != "" {
		k.Origin = s.Origin
	}
	return k
}
func (s *Subject) Type() string          { return snapshotType }
func (s *Subject) Version() string       { return s.Ver }
func (s *Subject) ActivityAt() time.Time { return time.Time{} }
func (s *Subject) Open() bool            { return s.ClosedAt.IsZero() }
func (s *Subject) ClosedTime() time.Time { return s.ClosedAt }
func (s *Subject) Label() string         { return s.ID }
func (s *Subject) URL() string           { return "" }
func (s *Subject) Scope() string         { return "all" }
func (s *Subject) Author() string        { return s.By }
func (s *Subject) CEL() map[string]any {
	state := "open"
	if !s.Open() {
		state = "closed"
	}
	return map[string]any{"state": state, "version": s.Ver, "author": s.By}
}
