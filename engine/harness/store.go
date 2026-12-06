package harness

import (
	"context"
	"encoding/json"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/engine"
	"github.com/jgchn/jingles/engine/internal/store"
)

// Store is the harness's store as a test sees it: what the engine and
// api-proxy recorded, and the few writes a test makes to stand in for them
// (a run left by an earlier process, an audit entry api-proxy would have
// written). Its methods are the store's.
type Store struct{ s *store.Store }

// Store is the harness's store.
func (h *Harness) Store() Store { return Store{h.st} }

// AgentSubject is an agent's state on one subject; PendingPing a ping not
// sent yet.
type (
	AgentSubject = store.AgentSubject
	PendingPing  = store.PendingPing
)

func (s Store) GetRun(ctx context.Context, id int64) (*core.Run, error) { return s.s.GetRun(ctx, id) }

func (s Store) SubjectRuns(ctx context.Context, key core.SubjectKey, agent string, limit int) ([]*core.Run, error) {
	return s.s.SubjectRuns(ctx, key, agent, limit)
}

func (s Store) RunAudit(ctx context.Context, runID int64) ([]*core.AuditEntry, error) {
	return s.s.RunAudit(ctx, runID)
}

func (s Store) GetSubject(ctx context.Context, key core.SubjectKey) (core.Snapshot, error) {
	return s.s.GetSubject(ctx, key)
}

func (s Store) GetAgentSubject(ctx context.Context, agent string, key core.SubjectKey) (*AgentSubject, error) {
	return s.s.GetAgentSubject(ctx, agent, key)
}

// SubjectAudit is the audit on subject key, newest first; agent and action
// filter it unless "".
func (s Store) SubjectAudit(ctx context.Context, key core.SubjectKey, agent, action string) ([]*core.AuditEntry, error) {
	return s.s.SubjectAudit(ctx, key, agent, action)
}

// GetScriptKey is script agent agent's stored state key.
func (s Store) GetScriptKey(ctx context.Context, agent, key string) (json.RawMessage, time.Time, error) {
	return s.s.GetScriptKey(ctx, agent, key)
}

func (s Store) PendingPings(ctx context.Context) ([]PendingPing, error) { return s.s.PendingPings(ctx) }

func (s Store) CreateRun(ctx context.Context, r *core.Run) error { return s.s.CreateRun(ctx, r) }

func (s Store) UpdateRun(ctx context.Context, r *core.Run) error { return s.s.UpdateRun(ctx, r) }

func (s Store) AppendAudit(ctx context.Context, e *core.AuditEntry) error {
	return s.s.AppendAudit(ctx, e)
}

func (s Store) MarkRunPushed(ctx context.Context, id int64) error { return s.s.MarkRunPushed(ctx, id) }

func (s Store) PutSubject(ctx context.Context, snap core.Snapshot, at time.Time) error {
	return s.s.PutSubject(ctx, snap, at)
}

// SetPaused pauses the engine, or resumes it.
func (s Store) SetPaused(ctx context.Context, paused bool, at time.Time) error {
	v := "false"
	if paused {
		v = "true"
	}
	return s.s.SetKV(ctx, engine.KVPaused, v, at)
}
