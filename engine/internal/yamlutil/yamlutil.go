// Package yamlutil holds the YAML pieces config.yaml and agent files share:
// strict decoding below custom unmarshalers, ordered maps, and durations.
package yamlutil

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// DecodeStrict decodes n into v, rejecting unknown keys. yaml.v3 drops
// KnownFields when it calls a custom UnmarshalYAML, so those re-decode with it.
func DecodeStrict(n *yaml.Node, v any) error {
	b, err := yaml.Marshal(n)
	if err != nil {
		return err
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("line %d: %w", n.Line, unwrapTypeError(err))
	}
	return nil
}

// unwrapTypeError keeps yaml.v3's messages without their line numbers, which
// are relative to the re-encoded fragment, or Go type names.
func unwrapTypeError(err error) error {
	var te *yaml.TypeError
	if !errors.As(err, &te) {
		return err
	}
	msgs := make([]string, len(te.Errors))
	for i, m := range te.Errors {
		m = lineRE.ReplaceAllString(m, "")
		msgs[i] = inTypeRE.ReplaceAllString(m, "")
	}
	return errors.New(strings.Join(msgs, "; "))
}

var (
	lineRE   = regexp.MustCompile(`^line \d+: `)
	inTypeRE = regexp.MustCompile(` in type .*$`)
)

// Item is one entry of a Named map.
type Item[T any] struct {
	Name  string
	Value T
}

// Named is a YAML mapping that keeps its keys' order, for entries that may refer
// to the ones before them.
type Named[T any] []Item[T]

func (m *Named[T]) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: want a mapping", n.Line)
	}
	seen := map[string]bool{}
	out := make(Named[T], 0, len(n.Content)/2)
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if k.Kind != yaml.ScalarNode {
			return fmt.Errorf("line %d: keys must be strings", k.Line)
		}
		if seen[k.Value] {
			return fmt.Errorf("line %d: %q is defined twice", k.Line, k.Value)
		}
		seen[k.Value] = true
		var val T
		if err := DecodeStrict(v, &val); err != nil {
			return fmt.Errorf("%s: %w", k.Value, err)
		}
		out = append(out, Item[T]{Name: k.Value, Value: val})
	}
	*m = out
	return nil
}

// Get returns the value named name.
func (m Named[T]) Get(name string) (T, bool) {
	for _, it := range m {
		if it.Name == name {
			return it.Value, true
		}
	}
	var zero T
	return zero, false
}

// Names lists the keys in order.
func (m Named[T]) Names() []string {
	out := make([]string, len(m))
	for i, it := range m {
		out[i] = it.Name
	}
	return out
}

// Duration accepts "90s", "30m", "48h", "2d", Go durations like "1h30m", or a
// number of seconds.
type Duration time.Duration

var shortDuration = regexp.MustCompile(`^(\d+)([smhd])$`)

// ParseDuration parses the forms Duration accepts.
func ParseDuration(s string) (time.Duration, error) {
	if m := shortDuration.FindStringSubmatch(s); m != nil {
		n, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil {
			return 0, err
		}
		unit := map[string]time.Duration{"s": time.Second, "m": time.Minute, "h": time.Hour, "d": 24 * time.Hour}[m[2]]
		return time.Duration(n) * unit, nil
	}
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return time.Duration(n) * time.Second, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q; use for example 30m, 48h, 2d", s)
	}
	return d, nil
}

func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.ScalarNode {
		return fmt.Errorf("line %d: want a duration", n.Line)
	}
	v, err := ParseDuration(n.Value)
	if err != nil {
		return fmt.Errorf("line %d: %w", n.Line, err)
	}
	if v < 0 {
		return fmt.Errorf("line %d: duration %q is negative", n.Line, n.Value)
	}
	*d = Duration(v)
	return nil
}

// D is the value as a time.Duration.
func (d Duration) D() time.Duration { return time.Duration(d) }
