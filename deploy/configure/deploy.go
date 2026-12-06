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
	// Instances are more connections of the adapter, one per name a key lists,
	// each with keys of its own.
	Instances *instancesDecl `yaml:"instances"`
}

// instancesDecl is what each name in List renders, as if the adapter declared
// it itself (withInstances).
type instancesDecl struct {
	// List is the list key naming the instances: lowercase words joined by -.
	List string `yaml:"list"`
	// Prefix starts an instance's keys: <prefix><NAME>_<KEY>, NAME its name
	// uppercased with - as _.
	Prefix string `yaml:"prefix"`
	// Keys, Config, and Secrets are as the adapter's own, per instance. Their
	// templates' ${KEY} is the instance's key and ${NAME} its name, which
	// config paths and Secret names may hold too.
	Keys    map[string]keyDecl  `yaml:"keys"`
	Config  settings            `yaml:"config"`
	Secrets map[string][]string `yaml:"secrets"`
}

// instanceName is the template key of an instance's name.
const instanceName = "NAME"

var instanceNameRE = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// decl is a's deploy.yaml with the instances env names added (withInstances);
// parseEnv reported any error that leaves out.
func (a *adapterDir) decl(env map[string]string) *deployDecl {
	d, _ := a.deploy.withInstances(env)
	return d
}

// withInstances is d with each instance env's list key names added to its own
// keys, config, and Secrets, under the instance's keys, so the rest of
// configure treats them as d's. Errors never include a value.
func (d *deployDecl) withInstances(env map[string]string) (*deployDecl, error) {
	in := d.Instances
	if in == nil {
		return d, nil
	}
	out := *d
	out.Keys, out.Config = maps.Clone(d.Keys), slices.Clone(d.Config)
	out.Secrets = map[string][]string{}
	maps.Copy(out.Secrets, d.Secrets)
	var errs []error
	for _, name := range splitList(env[in.List]) {
		if !instanceNameRE.MatchString(name) {
			errs = append(errs, fmt.Errorf("%s: %q is not lowercase words joined by -", in.List, name))
			continue
		}
		key := func(k string) string {
			return in.Prefix + strings.ReplaceAll(strings.ToUpper(name), "-", "_") + "_" + k
		}
		rename := func(s string) string {
			return os.Expand(s, func(ref string) string {
				k, cut, ok := strings.Cut(ref, "%")
				if k == instanceName {
					return name
				}
				if ok {
					cut = "%" + cut
				}
				return "${" + key(k) + cut + "}"
			})
		}
		if k := slices.IndexFunc(slices.Sorted(maps.Keys(in.Keys)), func(k string) bool { _, ok := out.Keys[key(k)]; return ok }); k >= 0 {
			errs = append(errs, fmt.Errorf("%s: %s's keys clash with keys already declared; rename it", in.List, name))
			continue
		}
		for k, kd := range in.Keys {
			out.Keys[key(k)] = kd
		}
		for _, st := range in.Config {
			out.Config = append(out.Config, setting{rename(st.path), walkStrings(st.value, rename)})
		}
		for s, keys := range in.Secrets {
			var own []string
			for _, k := range keys {
				own = append(own, key(k))
			}
			out.Secrets[rename(s)] = own
		}
	}
	return &out, errors.Join(errs...)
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
	errs = append(errs, compileKeys("keys", d.Keys)...)
	known := func(keys map[string]keyDecl, where string, names ...string) {
		for _, k := range names {
			if _, ok := keys[k]; !ok {
				errs = append(errs, fmt.Errorf("%s: %s is not one of keys", where, k))
			}
		}
	}
	checkSettings := func(keys map[string]keyDecl, where string, s settings) {
		for _, st := range s {
			known(keys, where+"."+st.path, templateKeys(st.value)...)
		}
	}
	checkSecrets := func(keys map[string]keyDecl, where string, s map[string][]string) {
		for name, names := range s {
			known(keys, where+"."+name, names...)
		}
	}
	checkSettings(d.Keys, "config", d.Config)
	checkSecrets(d.Keys, "secrets", d.Secrets)
	for name, c := range d.Connections {
		known(d.Keys, "connections."+name, c.Needs...)
	}
	if a := d.Alerts; a != nil {
		known(d.Keys, "alerts.needs", a.Needs...)
		checkSettings(d.Keys, "alerts.config", a.Config)
		checkSecrets(d.Keys, "alerts.secrets", a.Secrets)
	}
	if in := d.Instances; in != nil {
		if !d.Keys[in.List].List {
			errs = append(errs, fmt.Errorf("instances.list: %s is not a list key of keys", in.List))
		}
		if !envKeyRE.MatchString(in.Prefix) || !strings.HasSuffix(in.Prefix, "_") {
			errs = append(errs, fmt.Errorf("instances.prefix: want an env key prefix ending in _, got %q", in.Prefix))
		}
		errs = append(errs, compileKeys("instances.keys", in.Keys)...)
		if _, ok := in.Keys[instanceName]; ok {
			errs = append(errs, fmt.Errorf("instances.keys: %s is the instance's name", instanceName))
		}
		keys := map[string]keyDecl{instanceName: {}}
		maps.Copy(keys, in.Keys)
		checkSettings(keys, "instances.config", in.Config)
		for _, st := range in.Config {
			known(keys, "instances.config", templateKeys(st.path)...)
		}
		checkSecrets(keys, "instances.secrets", in.Secrets)
		for name := range in.Secrets {
			known(keys, "instances.secrets", templateKeys(name)...)
		}
	}
	return errors.Join(errs...)
}

// compileKeys checks keys' names and settings and compiles their match:.
func compileKeys(where string, keys map[string]keyDecl) []error {
	var errs []error
	for k, kd := range keys {
		if !envKeyRE.MatchString(k) {
			errs = append(errs, fmt.Errorf("%s: %q is not an env key", where, k))
		}
		if kd.Match != "" {
			re, err := regexp.Compile(kd.Match)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s.%s.match: %w", where, k, err))
			}
			kd.re = re
			keys[k] = kd
		}
		if kd.Default != "" && len(kd.OneOf) > 0 && !slices.Contains(kd.OneOf, kd.Default) {
			errs = append(errs, fmt.Errorf("%s.%s: the default is not one of one_of", where, k))
		}
	}
	return errs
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
// only ${KEY} of a list key is the list, at any depth.
func expand(v any, keys map[string]keyDecl, env map[string]string) any {
	switch v := v.(type) {
	case string:
		if k, ok := strings.CutPrefix(v, "${"); ok && strings.HasSuffix(k, "}") && keys[strings.TrimSuffix(k, "}")].List {
			return splitList(env[strings.TrimSuffix(k, "}")])
		}
		return os.Expand(v, func(ref string) string {
			k, cut, ok := strings.Cut(ref, "%")
			val := env[k]
			if sep, star := strings.CutSuffix(cut, "*"); ok && star {
				if i := strings.LastIndex(val, sep); i >= 0 {
					val = val[:i]
				}
			}
			return val
		})
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = expand(e, keys, env)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = expand(e, keys, env)
		}
		return out
	}
	return v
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
		out[i] = setting{st.path, expand(st.value, a.decl(env).Keys, env)}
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
