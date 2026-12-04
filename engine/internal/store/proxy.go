package store

import (
	"context"
	"encoding/json"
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
