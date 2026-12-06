package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"
)

// deployFile is the file in an adapter's directory that says what jingles.env
// holds for it and what configure renders from that. configure applies every
// adapter's alike and names none.
const deployFile = "deploy.yaml"

// deployDecl is one adapter's deploy.yaml.
type deployDecl struct {
	// Keys are the jingles.env keys the adapter reads.
	Keys map[string]keyDecl `yaml:"keys"`
	// Retired are keys that mean nothing now, each with why: ignored with a
	// note, so an older jingles.env still renders.
	Retired map[string]string `yaml:"retired"`
	// Config sets config.yaml values, by dotted path, in order. A string in a
	// value is a template of the adapter's keys (see expand).
	Config settings `yaml:"config"`
	// Secrets are Secrets the overlay makes, by name, each key from the
	// jingles.env key of the same name. One whose keys are not all set is left
	// out.
	Secrets map[string][]string `yaml:"secrets"`
	// Connections are connections (made by settings.yaml or a grants file)
	// that stay only while every key they need is set; without one, the
	// connection and every agent granted on it are dropped.
	Connections map[string]struct {
		Needs []string `yaml:"needs"`
	} `yaml:"connections"`
	// Alerts is what ALERT_SINK=<adapter> renders.
	Alerts *struct {
		// Default makes this adapter the sink when ALERT_SINK is unset.
		Default bool                `yaml:"default"`
		Needs   []string            `yaml:"needs"`
		Config  settings            `yaml:"config"`
		Secrets map[string][]string `yaml:"secrets"`
	} `yaml:"alerts"`
}

// keyDecl is one jingles.env key of an adapter.
type keyDecl struct {
	Required bool     `yaml:"required"`
	Default  string   `yaml:"default"`
	OneOf    []string `yaml:"one_of"`
	// Match is a regexp a set value must match, and Must says what it means,
	// for the error: "<KEY> must <must>". The value is never echoed.
	Match string `yaml:"match"`
	Must  string `yaml:"must"`
	// List is a comma-separated list: a template of only this key is a list.
	List bool `yaml:"list"`

	re *regexp.Regexp
}

// settings are config.yaml values by dotted path, in the file's order.
type settings []setting

type setting struct {
	path  string
	value any
}

func (s *settings) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind != yaml.MappingNode {
		return errors.New("config: want a mapping of dotted paths")
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		var v any
		if err := n.Content[i+1].Decode(&v); err != nil {
			return err
		}
		*s = append(*s, setting{n.Content[i].Value, v})
	}
	return nil
}

var envKeyRE = regexp.MustCompile(`^[A-Z][A-Z0-9_]*$`)

// readDeploy reads an adapter's deploy.yaml; none is an empty one.
func readDeploy(file string) (*deployDecl, error) {
	b, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return &deployDecl{}, nil
	}
	if err != nil {
		return nil, err
	}
	d := &deployDecl{}
	dec := yaml.NewDecoder(strings.NewReader(string(b)))
	dec.KnownFields(true)
	if err := dec.Decode(d); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	if err := d.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	return d, nil
}

// validate checks that d names only keys it declares.
func (d *deployDecl) validate() error {
	var errs []error
	known := func(where string, keys ...string) {
		for _, k := range keys {
			if _, ok := d.Keys[k]; !ok {
				errs = append(errs, fmt.Errorf("%s: %s is not one of keys", where, k))
			}
		}
	}
	for k, kd := range d.Keys {
		if !envKeyRE.MatchString(k) {
			errs = append(errs, fmt.Errorf("keys: %q is not an env key", k))
		}
		if kd.Match != "" {
			re, err := regexp.Compile(kd.Match)
			if err != nil {
				errs = append(errs, fmt.Errorf("keys.%s.match: %w", k, err))
			}
			kd.re = re
			d.Keys[k] = kd
		}
		if kd.Default != "" && len(kd.OneOf) > 0 && !slices.Contains(kd.OneOf, kd.Default) {
			errs = append(errs, fmt.Errorf("keys.%s: the default is not one of one_of", k))
		}
	}
	checkSettings := func(where string, s settings) {
		for _, st := range s {
			known(where+"."+st.path, templateKeys(st.value)...)
		}
	}
	checkSecrets := func(where string, s map[string][]string) {
		for name, keys := range s {
			known(where+"."+name, keys...)
		}
	}
	checkSettings("config", d.Config)
	checkSecrets("secrets", d.Secrets)
	for name, c := range d.Connections {
		known("connections."+name, c.Needs...)
	}
	if a := d.Alerts; a != nil {
		known("alerts.needs", a.Needs...)
		checkSettings("alerts.config", a.Config)
		checkSecrets("alerts.secrets", a.Secrets)
	}
	return errors.Join(errs...)
}

// templateKeys are the keys v's strings name.
func templateKeys(v any) []string {
	var keys []string
	walkStrings(v, func(s string) string {
		os.Expand(s, func(ref string) string {
			k, _, _ := strings.Cut(ref, "%")
			keys = append(keys, k)
			return ""
		})
		return s
	})
	return keys
}

// expand is v with each string expanded from env: ${KEY} is the key's value,
// and ${KEY%SEP*} its value cut before the last SEP, as in sh. A string that is
// only ${KEY} of a list key is the list.
func expand(v any, keys map[string]keyDecl, env map[string]string) any {
	if s, ok := v.(string); ok {
		if k, ok := strings.CutPrefix(s, "${"); ok && strings.HasSuffix(k, "}") && keys[strings.TrimSuffix(k, "}")].List {
			return splitList(env[strings.TrimSuffix(k, "}")])
		}
	}
	return walkStrings(v, func(s string) string {
		return os.Expand(s, func(ref string) string {
			k, cut, ok := strings.Cut(ref, "%")
			val := env[k]
			if sep, star := strings.CutSuffix(cut, "*"); ok && star {
				if i := strings.LastIndex(val, sep); i >= 0 {
					val = val[:i]
				}
			}
			return val
		})
	})
}

// walkStrings is v with f applied to every string in it.
func walkStrings(v any, f func(string) string) any {
	switch v := v.(type) {
	case string:
		return f(v)
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = walkStrings(e, f)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = walkStrings(e, f)
		}
		return out
	}
	return v
}

// splitList is a comma-separated list, trimmed, without empty entries.
func splitList(s string) []string {
	var out []string
	for _, e := range strings.Split(s, ",") {
		if e = strings.TrimSpace(e); e != "" {
			out = append(out, e)
		}
	}
	return out
}

// settings are s with their values expanded from env.
func (a *adapterDir) settings(s settings, env map[string]string) []setting {
	out := make([]setting, len(s))
	for i, st := range s {
		out[i] = setting{st.path, expand(st.value, a.deploy.Keys, env)}
	}
	return out
}

// declSecrets are the Secrets of s whose keys env all sets, in name order.
func declSecrets(s map[string][]string, env map[string]string) []secret {
	var out []secret
	for _, name := range slices.Sorted(maps.Keys(s)) {
		if !slices.ContainsFunc(s[name], func(k string) bool { return env[k] == "" }) {
			out = append(out, secret{name, s[name]})
		}
	}
	return out
}
