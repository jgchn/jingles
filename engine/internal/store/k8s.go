package store

import (
	"context"

	"github.com/jgchn/jingles/engine/internal/core"
)

// PinnedConfigMaps are the agents ConfigMaps that queued or running runs pinned,
// which retention must never delete.
func (s *Store) PinnedConfigMaps(ctx context.Context) (map[string]bool, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT agents_configmap FROM runs
		WHERE status IN (?, ?) AND agents_configmap != ''`, string(core.RunQueued), string(core.RunRunning))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}
