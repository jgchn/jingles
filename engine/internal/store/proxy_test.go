package store

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/jgchn/jingles/engine/internal/core"
)

func TestMarkRunPushed(t *testing.T) {
	s, _ := open(t)
	r := &core.Run{Agent: "pr-fixer", Kind: core.KindPR, Subject: pr, Trigger: "new_code",
		Status: core.RunRunning, Detail: "working", CreatedAt: t0}
	if err := s.CreateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	if err := s.MarkRunPushed(ctx, r.ID); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetRun(ctx, r.ID)
	if err != nil || !got.Pushed || got.Detail != "working" || got.Status != core.RunRunning {
		t.Errorf("after MarkRunPushed: %+v, %v", got, err)
	}
	if err := s.MarkRunPushed(ctx, 999); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown run: %v", err)
	}
	// The controller's update of a copy it read before the push keeps it.
	r.Status = core.RunFailed
	if err := s.UpdateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(ctx, r.ID); !got.Pushed || got.Status != core.RunFailed {
		t.Errorf("after UpdateRun: %+v", got)
	}
}

func TestGetScriptStateAt(t *testing.T) {
	s, _ := open(t)
	if _, _, err := s.GetScriptStateAt(ctx, "pr-assigner", pr, "abc"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing state: %v", err)
	}
	if err := s.PutScriptState(ctx, "pr-assigner", pr, "abc", json.RawMessage(`{"skip":true}`), t0); err != nil {
		t.Fatal(err)
	}
	v, at, err := s.GetScriptStateAt(ctx, "pr-assigner", pr, "abc")
	if err != nil || string(v) != `{"skip":true}` || !at.Equal(t0) {
		t.Errorf("GetScriptStateAt = %s, %v, %v", v, at, err)
	}
}
