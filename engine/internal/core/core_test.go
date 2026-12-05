package core

import (
	"testing"
	"time"
)

func TestSubjectKey(t *testing.T) {
	k, err := ParseSubjectKey("inference-sim/inference-sim#42")
	if err != nil || k != (SubjectKey{Repo: "inference-sim/inference-sim", Number: 42}) || k.String() != "inference-sim/inference-sim#42" {
		t.Errorf("ParseSubjectKey = %+v, %v", k, err)
	}
	for _, bad := range []string{"", "o/r", "o/r#", "o/r#0", "o/r#-1", "o#1", "/r#1", "o/r/x#1", "o/r#1x"} {
		if _, err := ParseSubjectKey(bad); err == nil {
			t.Errorf("ParseSubjectKey(%q) accepted", bad)
		}
	}
}

func TestSnapshotsForCEL(t *testing.T) {
	p := &PR{Repo: "o/r", Number: 3, HeadSHA: "abc", Author: "jgchn"}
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
	var s Snapshot = &Issue{Repo: "o/r", Number: 4}
	if s.Version() != "" || s.Kind() != KindIssue || s.CEL()["number"] != int64(4) {
		t.Errorf("issue snapshot = %v", s.CEL())
	}
}

func TestDecodeJSON(t *testing.T) {
	v, err := DecodeJSON([]byte(`{"id": 12345678901, "ratio": 0.5, "nodes": [{"n": 1}], "x": null}`))
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if m["id"] != int64(12345678901) || m["ratio"] != 0.5 || m["nodes"].([]any)[0].(map[string]any)["n"] != int64(1) || m["x"] != nil {
		t.Errorf("DecodeJSON = %#v", m)
	}
	if _, err := DecodeJSON([]byte(`{`)); err == nil {
		t.Error("bad JSON accepted")
	}
}

func TestFakeClock(t *testing.T) {
	t0 := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	c := NewFakeClock(t0)
	c.Advance(time.Hour)
	if !c.Now().Equal(t0.Add(time.Hour)) {
		t.Error("Advance")
	}
	if !RunQueued.Active() || RunSucceeded.Active() {
		t.Error("Active")
	}
}
