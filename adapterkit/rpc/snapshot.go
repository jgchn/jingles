package rpc

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// Wire is a snapshot as it crosses the wire, and as the store keeps it: every
// generic field of core.Snapshot, its CEL map, and the adapter's own JSON of it.
// In CEL timestamps are RFC 3339 and durations Go duration strings; the kind's
// schema says which is which (DecodeSnapshot).
type Wire struct {
	Key        core.SubjectKey `json:"key"`
	Type       string          `json:"type"`
	Version    string          `json:"version,omitempty"`
	ActivityAt time.Time       `json:"activity_at"`
	Open       bool            `json:"open"`
	ClosedAt   time.Time       `json:"closed_at"`
	Label      string          `json:"label,omitempty"`
	URL        string          `json:"url,omitempty"`
	Scope      string          `json:"scope,omitempty"`
	Author     string          `json:"author,omitempty"`
	CEL        json.RawMessage `json:"cel"`
	Data       json.RawMessage `json:"data,omitempty"`
}

// Snapshot is a core.Snapshot read from the wire, for the side that does not
// have the adapter's code. Its JSON is its Wire.
type Snapshot struct {
	w   Wire
	cel map[string]any
}

var _ core.Snapshot = (*Snapshot)(nil)

func (s *Snapshot) Key() core.SubjectKey         { return s.w.Key }
func (s *Snapshot) Type() string                 { return s.w.Type }
func (s *Snapshot) Version() string              { return s.w.Version }
func (s *Snapshot) ActivityAt() time.Time        { return s.w.ActivityAt }
func (s *Snapshot) Open() bool                   { return s.w.Open }
func (s *Snapshot) ClosedTime() time.Time        { return s.w.ClosedAt }
func (s *Snapshot) Label() string                { return s.w.Label }
func (s *Snapshot) URL() string                  { return s.w.URL }
func (s *Snapshot) Scope() string                { return s.w.Scope }
func (s *Snapshot) Author() string               { return s.w.Author }
func (s *Snapshot) Wire() Wire                   { return s.w }
func (s *Snapshot) MarshalJSON() ([]byte, error) { return json.Marshal(s.w) }

// CEL is a fresh copy each call, as an adapter's CEL builds a new map, so a
// caller may change it.
func (s *Snapshot) CEL() map[string]any { return copyValue(s.cel).(map[string]any) }

// Encode is snap's wire form. A *Snapshot is its own Wire unchanged.
func Encode(snap core.Snapshot) (Wire, error) {
	if s, ok := snap.(*Snapshot); ok {
		return s.w, nil
	}
	cel, err := json.Marshal(encodeValue(snap.CEL()))
	if err != nil {
		return Wire{}, fmt.Errorf("snapshot %s: encoding its CEL: %w", snap.Key(), err)
	}
	data, err := json.Marshal(snap)
	if err != nil {
		return Wire{}, fmt.Errorf("snapshot %s: %w", snap.Key(), err)
	}
	return Wire{
		Key: snap.Key(), Type: snap.Type(), Version: snap.Version(), ActivityAt: snap.ActivityAt(),
		Open: snap.Open(), ClosedAt: snap.ClosedTime(), Label: snap.Label(), URL: snap.URL(), Scope: snap.Scope(),
		Author: snap.Author(), CEL: cel, Data: data,
	}, nil
}

// encodeValue makes what json does not write as DecodeSnapshot reads it:
// durations become their Go strings.
func encodeValue(v any) any {
	switch x := v.(type) {
	case time.Duration:
		return x.String()
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = encodeValue(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = encodeValue(e)
		}
		return out
	}
	return v
}

// DecodeSnapshot reads w with its kind's schema, so CEL sees the Go types an
// adapter's own snapshot gives it: time.Time, time.Duration, int64, []any, and
// map[string]any (objects and maps), with dyn and fields outside the schema as
// core.DecodeJSON reads them. A value of the wrong type is an error.
func DecodeSnapshot(w Wire, schema adapter.KindSchema) (*Snapshot, error) {
	raw, err := core.DecodeJSON(w.CEL)
	if err != nil {
		return nil, fmt.Errorf("snapshot %s: reading its CEL: %w", w.Key, err)
	}
	cel, err := decodeValue(schema.Type(), raw, "")
	if err != nil {
		return nil, fmt.Errorf("snapshot %s: %w", w.Key, err)
	}
	m, ok := cel.(map[string]any)
	if !ok || m == nil {
		return nil, fmt.Errorf("snapshot %s: its CEL is not an object", w.Key)
	}
	return &Snapshot{w: w, cel: m}, nil
}

func decodeValue(t adapter.Type, v any, path string) (any, error) {
	if v == nil {
		switch t.Kind {
		case adapter.KindList:
			return []any(nil), nil
		case adapter.KindMap, adapter.KindObject:
			return map[string]any(nil), nil
		}
		return nil, nil
	}
	bad := func() (any, error) {
		return nil, fmt.Errorf("cel%s: want %s, got %T", path, t.Kind, v)
	}
	switch t.Kind {
	case adapter.KindString:
		if _, ok := v.(string); !ok {
			return bad()
		}
	case adapter.KindBool:
		if _, ok := v.(bool); !ok {
			return bad()
		}
	case adapter.KindInt:
		if _, ok := v.(int64); !ok {
			return bad()
		}
	case adapter.KindTimestamp:
		s, ok := v.(string)
		if !ok {
			return bad()
		}
		ts, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return nil, fmt.Errorf("cel%s: %w", path, err)
		}
		return ts, nil
	case adapter.KindDuration:
		s, ok := v.(string)
		if !ok {
			return bad()
		}
		d, err := time.ParseDuration(s)
		if err != nil {
			return nil, fmt.Errorf("cel%s: %w", path, err)
		}
		return d, nil
	case adapter.KindList:
		l, ok := v.([]any)
		if !ok {
			return bad()
		}
		for i, e := range l {
			var err error
			if l[i], err = decodeValue(*t.Elem, e, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return nil, err
			}
		}
	case adapter.KindMap, adapter.KindObject:
		m, ok := v.(map[string]any)
		if !ok {
			return bad()
		}
		for k, e := range m {
			ft, known := adapter.Dyn, true
			if t.Kind == adapter.KindMap {
				ft = *t.Elem
			} else {
				ft, known = t.Fields[k]
			}
			if !known {
				continue
			}
			var err error
			if m[k], err = decodeValue(ft, e, path+"."+k); err != nil {
				return nil, err
			}
		}
	}
	return v, nil
}

func copyValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		if x == nil {
			return x
		}
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = copyValue(e)
		}
		return out
	case []any:
		if x == nil {
			return x
		}
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = copyValue(e)
		}
		return out
	}
	return v
}

// Local is w as the adapter's own snapshot type, decoded by what it registered
// with core.RegisterSnapshot; a type it has none for (another origin's subject)
// is a *Snapshot whose CEL is read as dyn.
func Local(w Wire) (core.Snapshot, error) {
	if !core.SnapshotRegistered(w.Type) {
		return DecodeSnapshot(w, adapter.KindSchema{})
	}
	stored, err := json.Marshal(struct {
		Type  string          `json:"type"`
		Value json.RawMessage `json:"value"`
	}{w.Type, w.Data})
	if err != nil {
		return nil, err
	}
	return core.DecodeSnapshot(string(stored))
}
