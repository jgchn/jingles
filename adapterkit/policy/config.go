package policy

import (
	"fmt"
	"regexp"
	"strings"
)

var configKeyRE = regexp.MustCompile(`^[a-z_]+(\.[a-z_]+)*$`)

// Lookup finds a dotted key such as review.ignore_checks in config, the values
// CEL's config variable holds.
func Lookup(config map[string]any, key string) (any, bool) {
	var cur any = config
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

// ConfigKey reports whether key is a dotted config key such as
// review.ignore_checks.
func ConfigKey(key string) bool { return configKeyRE.MatchString(key) }

// StringList is Lookup for a key that must hold a list of strings, such as an
// agent's ignore_checks.
func StringList(config map[string]any, key string) ([]string, error) {
	if !configKeyRE.MatchString(key) {
		return nil, fmt.Errorf("%q is not a config key", key)
	}
	v, ok := Lookup(config, key)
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
