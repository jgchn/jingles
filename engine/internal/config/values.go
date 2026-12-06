package config

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/policy"
	"github.com/jgchn/jingles/adapterkit/yamlutil"
)

// Values is config as CEL's config variable sees it on connection conn's
// subjects: the settings, keyed as in the YAML, without connections and grants,
// with the agents' settings at the top, plus the connection's repos and its
// adapter's settings at the top.
// Durations are CEL durations. An unknown conn sees the settings alone.
func (c *Config) Values(conn string) map[string]any {
	if v, ok := c.connValues[conn]; ok {
		return v
	}
	if cn := c.Connections[conn]; cn != nil {
		return c.valuesOn(cn) // added since the load
	}
	return c.values
}

// JSONValues is Values for JSON readers, such as a run's context: the same keys,
// with durations in seconds, which JSON has no type for.
func (c *Config) JSONValues(conn string) map[string]any {
	return jsonDurations(c.Values(conn)).(map[string]any)
}

// valuesOn is Values for a connection.
func (c *Config) valuesOn(cn *Connection) map[string]any {
	out := make(map[string]any, len(c.values)+3)
	for k, v := range c.values {
		out[k] = v
	}
	for k, v := range connSettings(cn) {
		out[k] = v
	}
	return out
}

// connSettings is a connection's settings with its scope beside them, as CEL
// sees them.
func connSettings(cn *Connection) map[string]any {
	out := map[string]any{}
	for k, v := range toCEL(reflect.ValueOf(cn.Settings)).(map[string]any) {
		out[k] = v
	}
	out["scope"] = toCEL(reflect.ValueOf(cn.Scope))
	return out
}

func jsonDurations(v any) any {
	switch x := v.(type) {
	case time.Duration:
		return x.Seconds()
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = jsonDurations(e)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = jsonDurations(e)
		}
		return l
	}
	return v
}

// policySections are left out of Values: connections are added per connection
// (valuesOn), grants are policy, not settings, and the agents' settings are
// spread at the top.
var policySections = []string{"agents", "connections", "agent_settings"}

// celValues is the engine's settings with the agents' at the top; validate
// refuses an agent setting that shadows an engine one.
func (c *Config) celValues() map[string]any {
	out := toCEL(reflect.ValueOf(*c)).(map[string]any)
	for _, k := range policySections {
		delete(out, k)
	}
	for k, v := range c.AgentSettings {
		out[k] = agentValue(v)
	}
	return out
}

// shortDuration is yamlutil.Duration's short form, 30m or 3d.
var shortDuration = regexp.MustCompile(`^\d+[smhd]$`)

// agentValue is an agent setting as CEL sees it: as decoded, except that a
// string reading as a duration (30m, 3d, 1h30m) is one, as typed settings were.
func agentValue(v any) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		if shortDuration.MatchString(x) {
			d, _ := yamlutil.ParseDuration(x)
			return d
		}
		if d, err := time.ParseDuration(x); err == nil && x != "0" {
			return d
		}
		return x
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = agentValue(e)
		}
		return m
	case []any:
		l := make([]any, len(x))
		for i, e := range x {
			l[i] = agentValue(e)
		}
		return l
	}
	return toCEL(reflect.ValueOf(v))
}

var durationType = reflect.TypeOf(Duration(0))

func toCEL(v reflect.Value) any {
	if v.Type() == durationType {
		return time.Duration(v.Int())
	}
	switch v.Kind() {
	case reflect.Interface:
		if v.IsNil() {
			return nil
		}
		return toCEL(v.Elem())
	case reflect.Pointer:
		if v.IsNil() {
			return nil
		}
		return toCEL(v.Elem())
	case reflect.Struct:
		m := map[string]any{}
		for i := range v.NumField() {
			f := v.Type().Field(i)
			name, _, _ := strings.Cut(f.Tag.Get("yaml"), ",")
			if !f.IsExported() || name == "" || name == "-" {
				continue
			}
			m[name] = toCEL(v.Field(i))
		}
		return m
	case reflect.Map:
		m := map[string]any{}
		for _, k := range v.MapKeys() {
			m[k.String()] = toCEL(v.MapIndex(k))
		}
		return m
	case reflect.Slice:
		l := make([]any, v.Len())
		for i := range l {
			l[i] = toCEL(v.Index(i))
		}
		return l
	case reflect.Int, reflect.Int64:
		return v.Int()
	case reflect.Float64:
		// Settings an adapter returned came through JSON; CEL wants an int
		// where they hold one.
		if f := v.Float(); f == float64(int64(f)) {
			return int64(f)
		}
		return v.Float()
	case reflect.String:
		return v.String()
	}
	return v.Interface()
}

// Lookup finds a dotted key such as review.ignore_checks in Values(conn).
func (c *Config) Lookup(conn, key string) (any, bool) { return policy.Lookup(c.Values(conn), key) }

// StringList is Lookup for a key that must hold a list of strings, such as an
// agent's ignore_checks, on connection conn.
func (c *Config) StringList(conn, key string) ([]string, error) {
	return policy.StringList(c.Values(conn), key)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
