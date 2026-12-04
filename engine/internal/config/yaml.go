package config

import (
	"fmt"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/internal/yamlutil"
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

// Paginate is `true` (follow a REST list's Link pages) or a list of GraphQL
// connection names to page through.
type Paginate struct {
	All         bool
	Connections []string
}

func (p *Paginate) UnmarshalYAML(n *yaml.Node) error {
	switch n.Kind {
	case yaml.ScalarNode:
		return n.Decode(&p.All)
	case yaml.SequenceNode:
		return n.Decode(&p.Connections)
	}
	return fmt.Errorf("line %d: paginate is true or a list of connections", n.Line)
}
