package github

import (
	"maps"
	"slices"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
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

// Its author is the author CEL sees.
func TestSnapshotAuthor(t *testing.T) {
	for _, snap := range []core.Snapshot{&ghclient.PR{AuthorLogin: "alice"}, &ghclient.Issue{AuthorLogin: "alice"}} {
		if snap.Author() != "alice" || snap.CEL()["author"] != "alice" {
			t.Errorf("%T: author %q, CEL %v", snap, snap.Author(), snap.CEL()["author"])
		}
	}
}

func TestCheckAlertTo(t *testing.T) {
	for to, ok := range map[string]bool{"o/r#12": true, "my.org/a-b_c#1": true, "o/r": false, "o/r#0": false, "o/r#x": false, "#3": false, "o/r/s#3": false} {
		if err := CheckAlertTo(to, adapter.Definitions{}); (err == nil) != ok {
			t.Errorf("%q: %v", to, err)
		}
	}
	if id := Identity("jo"); id.Name != "jo" || id.Email != "jo@users.noreply.github.com" {
		t.Errorf("identity %+v", id)
	}
}
