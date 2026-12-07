package config

import (
	"encoding/json"
	"fmt"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapterkit/yamlutil"
)

// Duration and Named are the shared YAML forms.
type (
	Duration     = yamlutil.Duration
	Named[T any] = yamlutil.Named[T]
)

// UnmarshalYAML reads the three forms of a grant entry.
func (e *GrantEntry) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		*e = GrantEntry{Action: n.Value}
		return nil
	case yaml.MappingNode:
	default:
		return fmt.Errorf("line %d: a grant entry is action, action: scope, or action: {scope, max, target}", n.Line)
	}
	if len(n.Content) != 2 {
		return fmt.Errorf("line %d: a grant entry names exactly one action", n.Line)
	}
	k, v := n.Content[0], n.Content[1]
	*e = GrantEntry{Action: k.Value}
	switch v.Kind {
	case yaml.ScalarNode:
		e.Scope = v.Value
		return nil
	case yaml.MappingNode:
		var body struct {
			Scope  string `yaml:"scope"`
			Max    *int   `yaml:"max"`
			Target string `yaml:"target"`
		}
		if err := yamlutil.DecodeStrict(v, &body); err != nil {
			return fmt.Errorf("%s: %w", k.Value, err)
		}
		if body.Max != nil {
			if *body.Max < 1 {
				return fmt.Errorf("line %d: %s: max must be at least 1", v.Line, k.Value)
			}
			e.Max = *body.Max
		}
		e.Scope, e.Target = body.Scope, body.Target
		return nil
	}
	return fmt.Errorf("line %d: %s: want a scope name or {scope, max, target}", v.Line, k.Value)
}

// Definitions are a connection's actions: or scopes: as written: each entry as
// yamlutil.JSON gives it, for the adapter to parse (adapter.Connection.Actions).
type Definitions map[string]json.RawMessage

func (d *Definitions) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: want a mapping of names", n.Line)
	}
	out := Definitions{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			return fmt.Errorf("line %d: names must be strings", k.Line)
		}
		if _, ok := out[k.Value]; ok {
			return fmt.Errorf("line %d: %q is defined twice", k.Line, k.Value)
		}
		js, err := yamlutil.JSON(v)
		if err != nil {
			return fmt.Errorf("%s: %w", k.Value, err)
		}
		out[k.Value] = js
	}
	*d = out
	return nil
}
