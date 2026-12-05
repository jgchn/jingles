package conformance

import (
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adaptertest"
)

func TestCELErrors(t *testing.T) {
	schema := adaptertest.ThingSchema.Type()
	good := (&adaptertest.Thing{ID: "a", At: time.Now(), Tags: []string{"x"}}).CEL()
	if errs := celErrors("a", schema, good); len(errs) != 0 {
		t.Errorf("a good snapshot: %v", errs)
	}
	for name, cel := range map[string]map[string]any{
		"extra field": {"id": "a", "color": "red"},
		"int":         {"rev": 1},
		"timestamp":   {"at": "2026-05-01T00:00:00Z"},
		"nested":      {"steps": []any{map[string]any{"took": "1s"}}},
		"object":      {"owner": map[string]any{"nick": "x"}},
	} {
		if errs := celErrors("a", schema, cel); len(errs) != 1 {
			t.Errorf("%s: %v", name, errs)
		}
	}
}
