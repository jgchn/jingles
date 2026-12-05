package config

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"
)

// Values is config as CEL's config variable sees it: the settings, keyed as in
// the YAML, without the grants, vocabulary, and scopes. Durations are CEL
// durations.
func (c *Config) Values() map[string]any { return c.values }

// JSONValues is Values for JSON readers, such as a run's context: the same keys,
// with durations in seconds, which JSON has no type for.
func (c *Config) JSONValues() map[string]any { return jsonDurations(c.values).(map[string]any) }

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

// policySections are left out of Values: they are policy, not settings.
var policySections = []string{"agents", "actions", "scopes"}

func (c *Config) celValues() map[string]any {
	out := toCEL(reflect.ValueOf(*c)).(map[string]any)
	for _, k := range policySections {
		delete(out, k)
	}
	return out
}

var durationType = reflect.TypeOf(Duration(0))

func toCEL(v reflect.Value) any {
	if v.Type() == durationType {
		return time.Duration(v.Int())
	}
	switch v.Kind() {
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
	case reflect.String:
		return v.String()
	}
	return v.Interface()
}

// Lookup finds a dotted key such as review.ignore_checks in Values.
func (c *Config) Lookup(key string) (any, bool) {
	var cur any = c.values
	for part := range strings.SplitSeq(key, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// StringList is Lookup for a key that must hold a list of strings, such as an
// agent's ignore_checks.
func (c *Config) StringList(key string) ([]string, error) {
	if !configKeyRE.MatchString(key) {
		return nil, fmt.Errorf("%q is not a config key", key)
	}
	v, ok := c.Lookup(key)
	l, isList := v.([]any)
	if !ok || !isList {
		return nil, fmt.Errorf("config key %s is not a list", key)
	}
	out := make([]string, 0, len(l))
	for _, e := range l {
		s, ok := e.(string)
		if !ok {
			return nil, fmt.Errorf("config key %s is not a list of strings", key)
		}
		out = append(out, s)
	}
	return out, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
