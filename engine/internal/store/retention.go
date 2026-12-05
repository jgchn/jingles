package store

import (
	"context"
	"database/sql"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

// Retention: what the engine's daily pass deletes. Runs rows are never deleted:
// they are small, and digests and cost reports read them.

func init() {
	migrations = append(migrations,
		// 10: when a subject closed, kept once retention drops its snapshot, so its
		// agents' state can still be deleted a window after the close. 0 while the
		// snapshot is there (it says).
		`
ALTER TABLE subjects ADD COLUMN closed_at INTEGER NOT NULL DEFAULT 0;
`)
}

// ClosedSubject is a subject retention looks at: closed, or with its snapshot
// already dropped.
type ClosedSubject struct {
	Key core.SubjectKey
	// ClosedAt is when it closed: the snapshot's closed_at, else when it was last
	// stored.
	ClosedAt time.Time
	// Dropped is true once its snapshot is gone.
	Dropped bool
}

// ClosedSubjects are every subject that is not open, or whose snapshot was dropped.
func (s *Store) ClosedSubjects(ctx context.Context) ([]ClosedSubject, error) {
	// CASE keeps json_extract off dropped snapshots, which are not JSON.
	rows, err := s.db.QueryContext(ctx, `SELECT repo, number, snapshot, closed_at, updated_at FROM subjects
		WHERE CASE WHEN snapshot = '' THEN 1 ELSE
		coalesce(json_extract(snapshot, '$.pr.State'), json_extract(snapshot, '$.issue.State')) != 'open' END`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClosedSubject
	for rows.Next() {
		var c ClosedSubject
		var js string
		var closed, updated int64
		if err := rows.Scan(&c.Key.Repo, &c.Key.Number, &js, &closed, &updated); err != nil {
			return nil, err
		}
		c.Dropped, c.ClosedAt = js == "", fromTS(closed)
		if !c.Dropped {
			snap, err := decodeSnapshot(js)
			if err != nil {
				return nil, err
			}
			c.ClosedAt, _ = snap.CEL()["closed_at"].(time.Time)
		}
		if c.ClosedAt.IsZero() {
			c.ClosedAt = fromTS(updated)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DropSnapshots drops a closed subject's snapshot JSON, shared and per agent, and
// keeps the small fields (last version, rounds, holds) and when it closed. A later
// snapshot, on a reopen, starts its agents from a baseline again.
func (s *Store) DropSnapshots(ctx context.Context, c ClosedSubject) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "UPDATE subjects SET snapshot = '', closed_at = ? WHERE repo = ? AND number = ?",
			ts(c.ClosedAt), c.Key.Repo, c.Key.Number); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE agent_subjects SET snapshot = '' WHERE repo = ? AND number = ?",
			c.Key.Repo, c.Key.Number)
		return err
	})
}

// ForgetSubject deletes everything kept per subject but its runs, their audit
// entries, and review delivery's records: the snapshot, every agent's state on
// it, its pings, and script agents' decisions.
func (s *Store) ForgetSubject(ctx context.Context, key core.SubjectKey) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		for _, table := range []string{"subjects", "agent_subjects", "agent_marks", "pings", "pending_pings", "script_state"} {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+table+" WHERE repo = ? AND number = ?", key.Repo, key.Number); err != nil {
				return err
			}
		}
		return nil
	})
}

// PruneAudit deletes audit entries from before before, except those of active
// runs and those still pending or unknown, which startup settles by marker.
func (s *Store) PruneAudit(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM audit WHERE at < ? AND outcome NOT IN (?, ?)
		AND run_id NOT IN (SELECT id FROM runs WHERE status IN (?, ?))`,
		ts(before), string(core.AuditPending), string(core.AuditUnknown), string(core.RunQueued), string(core.RunRunning))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// IncrementalVacuum gives the pages deleted rows freed back to the file system.
func (s *Store) IncrementalVacuum(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "PRAGMA incremental_vacuum")
	return err
}

// incrementalAutoVacuum switches the database to auto_vacuum=INCREMENTAL, so
// IncrementalVacuum can shrink it. A database made before the switch takes it
// only through one VACUUM, which rewrites the file (and needs as much free space
// again), so it runs once: the pragma reads back 2 afterwards.
func (s *Store) incrementalAutoVacuum(ctx context.Context) error {
	var mode int
	if err := s.db.QueryRowContext(ctx, "PRAGMA auto_vacuum").Scan(&mode); err != nil || mode == 2 {
		return err
	}
	if _, err := s.db.ExecContext(ctx, "PRAGMA auto_vacuum = INCREMENTAL"); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "VACUUM")
	return err
}
