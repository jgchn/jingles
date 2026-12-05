package engine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/core"
)

// notes is an adapter with a Source and nothing else: no Workspace.
const notes = "notes"

func init() {
	adapter.Register(adapter.Info{
		Name: notes, Capabilities: []adapter.Capability{adapter.CapSource},
		Kinds: []adapter.KindSchema{{Kind: "note", Fields: map[string]adapter.Type{
			"kind": adapter.String, "state": adapter.String, "version": adapter.String,
		}}},
	})
	core.RegisterSnapshot("notes.note", func(b []byte) (core.Snapshot, error) {
		var n note
		err := json.Unmarshal(b, &n)
		return &n, err
	})
}

type note struct{ ID string }

func (n *note) Key() core.SubjectKey  { return core.SubjectKey{Origin: notes, Kind: "note", ID: n.ID} }
func (n *note) Type() string          { return "notes.note" }
func (n *note) Version() string       { return "v1" }
func (n *note) ActivityAt() time.Time { return time.Time{} }
func (n *note) Open() bool            { return true }
func (n *note) ClosedTime() time.Time { return time.Time{} }
func (n *note) Label() string         { return n.ID }
func (n *note) URL() string           { return "" }
func (n *note) Scope() string         { return "all" }
func (n *note) CEL() map[string]any {
	return map[string]any{"kind": "note", "state": "open", "version": "v1"}
}

// noteSource lists one note.
type noteSource struct{}

func (noteSource) Kinds() []adapter.KindSchema {
	info, _ := adapter.Lookup(notes)
	return info.Kinds
}

func (noteSource) Poll(_ context.Context, w adapter.Watch) ([]adapter.Change, error) {
	n := &note{ID: "n1"}
	var agents []string
	for a := range w.Agents {
		agents = append(agents, a)
	}
	return []adapter.Change{{Key: n.Key(), Old: w.Last[n.Key()], New: n, Agents: agents}}, nil
}

func TestRunWithoutWorkspaceGetsNoMountsOrWorktree(t *testing.T) {
	h := newHarness(t, func(cfg *string, files map[string]string) {
		*cfg = strings.Replace(*cfg, "connections:\n", "connections:\n  notes: { adapter: notes, repos: [notes/all] }\n", 1) + `
agents:
  note-taker:
    notes: { read: [] }
`
		files["note-taker.md"] = `---
kind: agent
name: note-taker
description: "Reads notes."
runtime: claude
tools: Read
source: { connection: notes, kind: note, every: 1m }
first_sight: "true"
result_line: STATUS
ends:
  DONE: {}
---
Read the note.
`
	})
	h.others[notes] = noteSource{}
	h.step()
	if len(h.l.launched) != 1 {
		t.Fatalf("launched %d runs, want the note's", len(h.l.launched))
	}
	if spec := h.l.launched[0]; spec.Run.Subject.Origin != notes || len(spec.Mounts) != 0 || len(spec.Env) != 0 {
		t.Errorf("launched %v with mounts %v and env %v", spec.Run.Subject, spec.Mounts, spec.Env)
	}
}
