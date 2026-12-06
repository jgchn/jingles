package ghclient

import (
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

func TestSnapshotsForCEL(t *testing.T) {
	p := &PR{Origin: "github", Repo: "o/r", Number: 3, HeadSHA: "abc", AuthorLogin: "jgchn"}
	m := p.CEL()
	if m["version"] != "abc" || m["number"] != int64(3) || m["kind"] != "pr" || p.Version() != "abc" {
		t.Errorf("PR.CEL = %v", m)
	}
	// Unknown CI is none, and nil lists are empty lists, never null.
	if ci := m["ci"].(map[string]any); ci["state"] != CINone || len(ci["checks"].([]any)) != 0 {
		t.Errorf("ci = %v", ci)
	}
	if l, ok := m["labels"].([]any); !ok || l == nil {
		t.Errorf("labels = %#v", m["labels"])
	}
	if _, ok := m["last_requested_at"].(time.Time); !ok {
		t.Error("times reach CEL as timestamps")
	}
	var s core.Snapshot = &Issue{Origin: "github", Repo: "o/r", Number: 4}
	if s.Version() != "" || s.Key().Kind != ghcore.KindIssue || s.CEL()["number"] != int64(4) {
		t.Errorf("issue snapshot = %v", s.CEL())
	}
}

// Stored snapshots come back typed, with their origin.
func TestSnapshotRoundTrip(t *testing.T) {
	p := &PR{Origin: "github-jgchn", Repo: "jgchn/jingles", Number: 3, HeadSHA: "abc", State: "open"}
	js, err := core.EncodeSnapshot(p)
	if err != nil {
		t.Fatal(err)
	}
	back, err := core.DecodeSnapshot(js)
	if err != nil || back.Key() != Key("github-jgchn", ghcore.KindPR, "jgchn/jingles", 3) || !back.Open() || back.Version() != "abc" {
		t.Errorf("round trip = %+v, %v", back, err)
	}
}
