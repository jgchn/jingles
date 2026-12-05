// Package adaptertest registers a fake adapter for the core packages' tests, so
// they load config and agent files and store subjects without a real adapter.
// Only tests import it.
package adaptertest

import (
	"encoding/json"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/core"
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

func init() {
	adapter.Register(adapter.Info{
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
	})
	core.RegisterSnapshot(snapshotType, func(b []byte) (core.Snapshot, error) {
		var s Subject
		err := json.Unmarshal(b, &s)
		return &s, err
	})
}

const snapshotType = "fake.subject"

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
	Author   string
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
func (s *Subject) CEL() map[string]any {
	state := "open"
	if !s.Open() {
		state = "closed"
	}
	return map[string]any{"state": state, "version": s.Ver, "author": s.Author}
}
