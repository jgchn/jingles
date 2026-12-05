package core

import (
	"encoding/json"
	"testing"
	"time"
)

func TestSubjectKey(t *testing.T) {
	want := SubjectKey{Origin: "github", Kind: KindPR, ID: "inference-sim/blis#12"}
	k, err := ParseSubjectKey("github/pr/inference-sim/blis#12")
	if err != nil || k != want || k.String() != "github/pr/inference-sim/blis#12" {
		t.Errorf("ParseSubjectKey = %+v, %v", k, err)
	}
	for _, bad := range []string{"", "github", "github/pr", "github/pr/", "GitHub/pr/x", "github/PR/x", "/pr/x"} {
		if _, err := ParseSubjectKey(bad); err == nil {
			t.Errorf("ParseSubjectKey(%q) accepted", bad)
		}
	}
	// JSON and the store see the string form, also as a map key.
	b, err := json.Marshal(map[SubjectKey]SubjectKey{want: want})
	if err != nil || string(b) != `{"github/pr/inference-sim/blis#12":"github/pr/inference-sim/blis#12"}` {
		t.Errorf("JSON = %s, %v", b, err)
	}
	var back SubjectKey
	if err := back.Scan("schedule/slot/daily-digest@2026-12-05"); err != nil || back.ID != "daily-digest@2026-12-05" {
		t.Errorf("Scan = %+v, %v", back, err)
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
