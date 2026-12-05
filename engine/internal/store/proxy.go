package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

// Accessors api-proxy needs beyond the shared ones.

// MarkRunPushed records that a run's push landed. It touches only pushed: the
// controller owns the run's other fields and may be updating them at the same time
// from its own process.
func (s *Store) MarkRunPushed(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, "UPDATE runs SET pushed = 1 WHERE id = ?", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// GetScriptStateAt is GetScriptState with the time the value was written, for the
// state API's StateRecord.
func (s *Store) GetScriptStateAt(ctx context.Context, agent string, key core.SubjectKey, head string) (json.RawMessage, time.Time, error) {
	var v string
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT value, updated_at FROM script_state WHERE agent = ?
		AND repo = ? AND number = ? AND head = ?`, agent, key.Repo, key.Number, head).Scan(&v, &at)
	if err != nil {
		return nil, time.Time{}, notFound(err)
	}
	return json.RawMessage(v), fromTS(at), nil
}

// GetScriptKey returns a script agent's keyed record, which spans subjects, and
// when it was written, or ErrNotFound.
func (s *Store) GetScriptKey(ctx context.Context, agent, key string) (json.RawMessage, time.Time, error) {
	var v string
	var at int64
	err := s.db.QueryRowContext(ctx, `SELECT value, updated_at FROM script_keys WHERE agent = ? AND key = ?`,
		agent, key).Scan(&v, &at)
	if err != nil {
		return nil, time.Time{}, notFound(err)
	}
	return json.RawMessage(v), fromTS(at), nil
}

// PutScriptKey stores a script agent's keyed record.
func (s *Store) PutScriptKey(ctx context.Context, agent, key string, value json.RawMessage, at time.Time) error {
	if !json.Valid(value) {
		return errors.New("script state must be JSON")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO script_keys (agent, key, value, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (agent, key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		agent, key, string(value), ts(at))
	return err
}
