package ghapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jgchn/jingles/engine/internal/adapter/github/markers"
)

// editBodies applies fn to every declared body field present in body (a copy is
// edited, body is left alone). A field is "body" or a path through lists such as
// "comments[].body". A declared field holding anything but a string is an error,
// so text cannot slip past the stripping inside an object.
func editBodies(body map[string]any, fields []string, fn func(string) string) (map[string]any, int, error) {
	out, _ := cloneJSON(body).(map[string]any)
	n := 0
	for _, f := range fields {
		k, err := editPath(out, strings.Split(f, "."), fn)
		if err != nil {
			return nil, 0, fmt.Errorf("body field %s: %v", f, err)
		}
		n += k
	}
	return out, n, nil
}

func editPath(v any, path []string, fn func(string) string) (int, error) {
	m, ok := v.(map[string]any)
	if !ok {
		return 0, fmt.Errorf("is not an object")
	}
	key, list := strings.CutSuffix(path[0], "[]")
	x, present := m[key]
	if !present || x == nil {
		return 0, nil
	}
	if list {
		items, ok := x.([]any)
		if !ok {
			return 0, fmt.Errorf("%s is not a list", key)
		}
		n := 0
		for i, it := range items {
			if len(path) == 1 {
				s, ok := it.(string)
				if !ok {
					return 0, fmt.Errorf("%s[%d] is not a string", key, i)
				}
				items[i] = fn(s)
				n++
				continue
			}
			k, err := editPath(it, path[1:], fn)
			if err != nil {
				return 0, err
			}
			n += k
		}
		return n, nil
	}
	if len(path) > 1 {
		return editPath(x, path[1:], fn)
	}
	s, ok := x.(string)
	if !ok {
		return 0, fmt.Errorf("is not a string")
	}
	m[key] = fn(s)
	return 1, nil
}

// stripped is body with HTML comments stripped from its body fields, as the
// idempotency check and the audit log compare it: no markers, so one body posted
// twice compares equal.
func stripped(body map[string]any, fields []string) (map[string]any, error) {
	out, _, err := editBodies(body, fields, func(s string) string {
		return strings.TrimSpace(markers.StripComments(s))
	})
	return out, err
}

// marked is body with every body field stripped and ending in m. A create that
// carries none of its body fields gets the first plain one, so every create has a
// marker to be found by; an edit is left without, since adding a field would
// change what it edits. It reports whether any field carries the marker.
func marked(body map[string]any, fields []string, m markers.Marker, create bool) (map[string]any, bool, error) {
	out, n, err := editBodies(body, fields, func(s string) string { return markers.WithMarker(s, m) })
	if err != nil || n > 0 || !create {
		return out, n > 0, err
	}
	for _, f := range fields {
		if !strings.Contains(f, ".") && !strings.HasSuffix(f, "[]") {
			out[f] = m.String()
			return out, true, nil
		}
	}
	return out, false, nil
}

// canonical is body as stable JSON: sorted keys, no HTML escaping.
func canonical(body map[string]any) string {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(body)
	return strings.TrimSpace(b.String())
}

func cloneJSON(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			out[k] = cloneJSON(e)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = cloneJSON(e)
		}
		return out
	}
	return v
}
