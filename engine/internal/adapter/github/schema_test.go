package github

import (
	"maps"
	"slices"
	"testing"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/core"
)

// The adapter's schemas, which agent files are checked against, list exactly the
// fields the snapshots emit.
func TestSnapshotsMatchSchemas(t *testing.T) {
	for _, tc := range []struct {
		snap   core.Snapshot
		schema adapter.KindSchema
	}{{&ghclient.PR{}, PR}, {&ghclient.Issue{}, Issue}} {
		got := slices.Sorted(maps.Keys(tc.snap.CEL()))
		if want := tc.schema.Type().FieldNames(); !slices.Equal(got, want) {
			t.Errorf("%s: CEL emits %v, schema has %v", tc.schema.Kind, got, want)
		}
	}
}
