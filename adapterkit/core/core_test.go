package core

import (
	"encoding/json"
	"testing"
	"time"
)

func TestSubjectKey(t *testing.T) {
	want := SubjectKey{Origin: "src", Kind: "change", ID: "acme/widget#12"}
	k, err := ParseSubjectKey("src/change/acme/widget#12")
	if err != nil || k != want || k.String() != "src/change/acme/widget#12" {
		t.Errorf("ParseSubjectKey = %+v, %v", k, err)
	}
	for _, bad := range []string{"", "src", "src/change", "src/change/", "Src/change/x", "src/CHANGE/x", "/change/x"} {
		if _, err := ParseSubjectKey(bad); err == nil {
			t.Errorf("ParseSubjectKey(%q) accepted", bad)
		}
	}
	// JSON and the store see the string form, also as a map key.
	b, err := json.Marshal(map[SubjectKey]SubjectKey{want: want})
	if err != nil || string(b) != `{"src/change/acme/widget#12":"src/change/acme/widget#12"}` {
		t.Errorf("JSON = %s, %v", b, err)
	}
	var back SubjectKey
	if err := back.Scan("schedule/slot/daily-digest@2026-12-05"); err != nil || back.ID != "daily-digest@2026-12-05" {
		t.Errorf("Scan = %+v, %v", back, err)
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
