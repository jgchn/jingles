package store

import (
	"context"
	"errors"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

// Accessors and tables the engine's watch and run loop need beyond the shared ones.

func init() {
	migrations = append(migrations,
		// 3: what the engine tracks per agent and subject beyond agent_subjects, and
		// pings waiting for their moment (green CI, the end of quiet hours).
		`
CREATE TABLE agent_marks (
	agent     TEXT    NOT NULL,
	repo      TEXT    NOT NULL,
	number    INTEGER NOT NULL,
	active_at INTEGER NOT NULL DEFAULT 0, -- last trigger, run, or wake; dormancy counts from it
	acked_at  INTEGER NOT NULL DEFAULT 0, -- newest comment hold.ack reacted to
	PRIMARY KEY (agent, repo, number)
);

CREATE TABLE pending_pings (
	agent      TEXT    NOT NULL,
	repo       TEXT    NOT NULL,
	number     INTEGER NOT NULL,
	kind       TEXT    NOT NULL,
	head       TEXT    NOT NULL,
	detail     TEXT    NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	PRIMARY KEY (agent, repo, number)
);
`,
		// 4: script agents' records that span subjects, by a name of their own (the
		// assigner's commit email cache, the CI approver's approvals per author).
		`
CREATE TABLE script_keys (
	agent      TEXT    NOT NULL,
	key        TEXT    NOT NULL,
	value      TEXT    NOT NULL, -- JSON
	updated_at INTEGER NOT NULL,
	PRIMARY KEY (agent, key)
);
`,
		// 5: whether a succeeded run's end was carried out, so a crash between
		// recording the run and carrying out its end is made good at startup. Runs
		// that ended before this migration count as carried out.
		`
ALTER TABLE runs ADD COLUMN end_applied INTEGER NOT NULL DEFAULT 0;
UPDATE runs SET end_applied = 1 WHERE status NOT IN ('queued', 'running');
`,
		// 6: the head a pinging run started on when it pushed a newer one.
		`
ALTER TABLE pending_pings ADD COLUMN run_head TEXT NOT NULL DEFAULT '';
`,
		// 7: the retry's look at failed runs (FailedRunsSince); status alone was
		// its prefix.
		`
CREATE INDEX runs_status_ended ON runs (status, ended_at);
DROP INDEX runs_status;
`,
		// 8: when each agent first watched each repo (watched_since).
		`
CREATE TABLE agent_repos (
	agent         TEXT    NOT NULL,
	repo          TEXT    NOT NULL,
	watched_since INTEGER NOT NULL,
	PRIMARY KEY (agent, repo)
);
`,
		// 9: the end state that asked for a pending ping, whose until: the ping
		// waits on. A ping pending from before has none and waits on the first end
		// of its agent with its kind.
		`
ALTER TABLE pending_pings ADD COLUMN end_state TEXT NOT NULL DEFAULT '';
`)
}

// WatchedSince is when the agent first watched repo, recording now as that time
// when it never has.
func (s *Store) WatchedSince(ctx context.Context, agent, repo string, now time.Time) (time.Time, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO agent_repos (agent, repo, watched_since) VALUES (?, ?, ?)
		ON CONFLICT (agent, repo) DO NOTHING`, agent, repo, ts(now)); err != nil {
		return time.Time{}, err
	}
	var at int64
	err := s.db.QueryRowContext(ctx, "SELECT watched_since FROM agent_repos WHERE agent = ? AND repo = ?", agent, repo).Scan(&at)
	return fromTS(at), err
}

// MarkEndApplied records that the run's end state was carried out.
func (s *Store) MarkEndApplied(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, "UPDATE runs SET end_applied = 1 WHERE id = ?", id)
	return err
}

// EndsToApply are the succeeded runs whose end was not carried out, oldest first.
func (s *Store) EndsToApply(ctx context.Context) ([]*core.Run, error) {
	return s.queryRuns(ctx, "SELECT "+runCols+" FROM runs WHERE status = ? AND end_applied = 0 ORDER BY id",
		string(core.RunSucceeded))
}

// Marks are the engine's per agent and subject times that agent_subjects lacks.
type Marks struct {
	ActiveAt time.Time
	AckedAt  time.Time
}

// GetMarks returns the agent's marks on a subject; zero when there are none.
func (s *Store) GetMarks(ctx context.Context, agent string, key core.SubjectKey) (Marks, error) {
	var active, acked int64
	err := s.db.QueryRowContext(ctx, `SELECT active_at, acked_at FROM agent_marks
		WHERE agent = ? AND repo = ? AND number = ?`, agent, key.Repo, key.Number).Scan(&active, &acked)
	if err = notFound(err); errors.Is(err, ErrNotFound) {
		return Marks{}, nil
	}
	return Marks{ActiveAt: fromTS(active), AckedAt: fromTS(acked)}, err
}

// PutMarks stores the agent's marks on a subject.
func (s *Store) PutMarks(ctx context.Context, agent string, key core.SubjectKey, m Marks) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO agent_marks (agent, repo, number, active_at, acked_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (agent, repo, number) DO UPDATE SET
		active_at = excluded.active_at, acked_at = excluded.acked_at`,
		agent, key.Repo, key.Number, ts(m.ActiveAt), ts(m.AckedAt))
	return err
}

// PendingPing is a ping an end state asked for that has not gone out yet.
type PendingPing struct {
	Agent    string
	Subject  core.SubjectKey
	EndState string // the end that asked for it
	Kind     string
	Version  string
	// RunVersion is the version the run started on when it pushed Version, which
	// the subject still shows until the watch sees the push; "" otherwise.
	RunVersion string
	Detail     string
	CreatedAt  time.Time
}

// PutPendingPing stores p, replacing any ping the agent still had pending on the
// subject: its newer end state is what counts.
func (s *Store) PutPendingPing(ctx context.Context, p PendingPing) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO pending_pings (agent, repo, number, end_state, kind, head,
		run_head, detail, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (agent, repo, number)
		DO UPDATE SET end_state = excluded.end_state, kind = excluded.kind, head = excluded.head,
		run_head = excluded.run_head, detail = excluded.detail, created_at = excluded.created_at`,
		p.Agent, p.Subject.Repo, p.Subject.Number, p.EndState, p.Kind, p.Version, p.RunVersion, p.Detail, ts(p.CreatedAt))
	return err
}

// DeletePendingPing drops the agent's pending ping on a subject, if any.
func (s *Store) DeletePendingPing(ctx context.Context, agent string, key core.SubjectKey) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM pending_pings WHERE agent = ? AND repo = ? AND number = ?",
		agent, key.Repo, key.Number)
	return err
}

// PendingPings are every pending ping, oldest first.
func (s *Store) PendingPings(ctx context.Context) ([]PendingPing, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent, repo, number, end_state, kind, head, run_head, detail,
		created_at FROM pending_pings ORDER BY created_at, agent, repo, number`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingPing
	for rows.Next() {
		var p PendingPing
		var at int64
		if err := rows.Scan(&p.Agent, &p.Subject.Repo, &p.Subject.Number, &p.EndState, &p.Kind, &p.Version, &p.RunVersion, &p.Detail, &at); err != nil {
			return nil, err
		}
		p.CreatedAt = fromTS(at)
		out = append(out, p)
	}
	return out, rows.Err()
}

// RepoSnapshots are the stored snapshots of a repo's open subjects of one kind.
// Closed ones are skipped: they only grow, and the watch looks at open ones only.
func (s *Store) RepoSnapshots(ctx context.Context, repo string, kind core.SubjectKind) ([]core.Snapshot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT snapshot FROM subjects WHERE repo = ? AND kind = ?
		AND CASE WHEN snapshot = '' THEN 0 ELSE
		coalesce(json_extract(snapshot, '$.pr.State'), json_extract(snapshot, '$.issue.State')) = 'open' END
		ORDER BY number`, repo, string(kind))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.Snapshot
	for rows.Next() {
		var js string
		if err := rows.Scan(&js); err != nil {
			return nil, err
		}
		snap, err := decodeSnapshot(js)
		if err != nil {
			return nil, err
		}
		out = append(out, snap)
	}
	return out, rows.Err()
}

// PushedBy reports whether a Jingles run pushed sha to the subject: a built-in
// push whose audit entry landed with that commit. A person's push wakes a
// subject; the fixer's own does not.
func (s *Store) PushedBy(ctx context.Context, key core.SubjectKey, sha string) (bool, error) {
	if sha == "" {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE repo = ? AND number = ?
		AND path = ? AND outcome = ? AND response_id = ?`,
		key.Repo, key.Number, core.ProxyPushPath, string(core.AuditOK), sha).Scan(&n)
	return n > 0, err
}

// SetRunTrigger changes a queued run's trigger, when a change promotes a waiting
// first-sight run.
func (s *Store) SetRunTrigger(ctx context.Context, id int64, trigger string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE runs SET trigger = ? WHERE id = ? AND status = ?", trigger, id, string(core.RunQueued))
	return err
}

// FailedRunsSince are the runs that failed at or after since, newest first: what
// the engine's retry looks at.
func (s *Store) FailedRunsSince(ctx context.Context, since time.Time) ([]*core.Run, error) {
	return s.queryRuns(ctx, "SELECT "+runCols+" FROM runs WHERE status = ? AND ended_at >= ? ORDER BY id DESC",
		string(core.RunFailed), ts(since))
}
