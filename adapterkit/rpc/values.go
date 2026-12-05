package rpc

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// Values is a map of CEL values (Connection.Values) whose JSON keeps their Go
// types without a schema: whole numbers come back int64, as core.DecodeJSON
// reads them, and durations and timestamps, which JSON has no type for, cross
// as {"$duration": "1h30m"} and {"$timestamp": "<RFC 3339>"}. A map with a key
// that starts with $ crosses as {"$map": {...}}, so no value is taken for a tag.
type Values map[string]any

func (v Values) MarshalJSON() ([]byte, error) {
	if v == nil {
		return []byte("null"), nil
	}
	return json.Marshal(tag(map[string]any(v)))
}

func (v *Values) UnmarshalJSON(b []byte) error {
	raw, err := core.DecodeJSON(b)
	if err != nil {
		return err
	}
	if raw == nil {
		*v = nil
		return nil
	}
	out, err := untag(raw)
	if err != nil {
		return err
	}
	m, ok := out.(map[string]any)
	if !ok {
		return fmt.Errorf("values: want an object, got %T", out)
	}
	*v = m
	return nil
}

func tag(v any) any {
	switch x := v.(type) {
	case time.Duration:
		return map[string]any{"$duration": x.String()}
	case time.Time:
		return map[string]any{"$timestamp": x.Format(time.RFC3339Nano)}
	case map[string]any:
		m := make(map[string]any, len(x))
		escape := false
		for k, e := range x {
			m[k] = tag(e)
			escape = escape || strings.HasPrefix(k, "$")
		}
		if escape {
			return map[string]any{"$map": m}
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = tag(e)
		}
		return l
	}
	return v
}

func untag(v any) (any, error) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 1 {
			for k, e := range x {
				switch k {
				case "$duration":
					s, _ := e.(string)
					return time.ParseDuration(s)
				case "$timestamp":
					s, _ := e.(string)
					return time.Parse(time.RFC3339Nano, s)
				case "$map":
					m, ok := e.(map[string]any)
					if !ok {
						return nil, fmt.Errorf("values: $map holds %T", e)
					}
					return untagEach(m)
				}
			}
		}
		return untagEach(x)
	case []any:
		for i, e := range x {
			var err error
			if x[i], err = untag(e); err != nil {
				return nil, err
			}
		}
	}
	return v, nil
}

func untagEach(m map[string]any) (any, error) {
	for k, e := range m {
		var err error
		if m[k], err = untag(e); err != nil {
			return nil, err
		}
	}
	return m, nil
}

// connectionWire is a Connection with its Values typed.
type connectionWire struct {
	adapter.Connection
	Values Values `json:"Values,omitempty"`
}

// EncodeConnection is c as POST /v1/open carries it: its JSON, which leaves out
// Secrets and Host, with Values as Values writes it.
func EncodeConnection(c adapter.Connection) ([]byte, error) {
	return json.Marshal(connectionWire{Connection: c, Values: c.Values})
}

// DecodeConnection reads what EncodeConnection wrote.
func DecodeConnection(b []byte) (adapter.Connection, error) {
	var w connectionWire
	if err := json.Unmarshal(b, &w); err != nil {
		return adapter.Connection{}, err
	}
	w.Connection.Values = w.Values
	return w.Connection, nil
}
