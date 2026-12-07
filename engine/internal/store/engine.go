package store

import (
	"context"
	"errors"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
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

// WatchedSince is when the agent first watched scope (a part of an origin its
// source lists on its own, such as forge/inference-sim/blis), recording now as
// that time when it never has.
func (s *Store) WatchedSince(ctx context.Context, agent, scope string, now time.Time) (time.Time, error) {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO agent_scopes (agent, scope, watched_since) VALUES (?, ?, ?)
		ON CONFLICT (agent, scope) DO NOTHING`, agent, scope, ts(now)); err != nil {
		return time.Time{}, err
	}
	var at int64
	err := s.db.QueryRowContext(ctx, "SELECT watched_since FROM agent_scopes WHERE agent = ? AND scope = ?", agent, scope).Scan(&at)
	return fromTS(at), err
}

// MarkEndApplied records that the run's end state was carried out.
func (s *Store) MarkEndApplied(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, "UPDATE runs SET end_applied = 1 WHERE id = ?", id)
	return err
}

// endActionsMigration is migration 13 (subjectkeys.go appends it, after
// records): the end state of a run whose end action waits for its
// connection's adapter, "" when none does.
const endActionsMigration = `ALTER TABLE runs ADD COLUMN end_action_due TEXT NOT NULL DEFAULT '';`

// SetEndActionDue records that the end action of the run's end state waits
// for its connection's adapter; "" records that it no longer does.
func (s *Store) SetEndActionDue(ctx context.Context, id int64, state string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE runs SET end_action_due = ? WHERE id = ?", state, id)
	return err
}

// EndActionsDue are the runs whose end action waits, oldest first, each with
// the end state it is of.
func (s *Store) EndActionsDue(ctx context.Context) ([]*core.Run, []string, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, end_action_due FROM runs WHERE end_action_due != '' ORDER BY id")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var ids []int64
	var states []string
	for rows.Next() {
		var id int64
		var state string
		if err := rows.Scan(&id, &state); err != nil {
			return nil, nil, err
		}
		ids, states = append(ids, id), append(states, state)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	runs := make([]*core.Run, len(ids))
	for i, id := range ids {
		if runs[i], err = s.GetRun(ctx, id); err != nil {
			return nil, nil, err
		}
	}
	return runs, states, nil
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
		WHERE agent = ? AND subject = ?`, agent, key).Scan(&active, &acked)
	if err = notFound(err); errors.Is(err, ErrNotFound) {
		return Marks{}, nil
	}
	return Marks{ActiveAt: fromTS(active), AckedAt: fromTS(acked)}, err
}

// PutMarks stores the agent's marks on a subject.
func (s *Store) PutMarks(ctx context.Context, agent string, key core.SubjectKey, m Marks) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO agent_marks (agent, subject, active_at, acked_at)
		VALUES (?, ?, ?, ?) ON CONFLICT (agent, subject) DO UPDATE SET
		active_at = excluded.active_at, acked_at = excluded.acked_at`,
		agent, key, ts(m.ActiveAt), ts(m.AckedAt))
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
	_, err := s.db.ExecContext(ctx, `INSERT INTO pending_pings (agent, subject, end_state, kind, version,
		run_version, detail, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (agent, subject)
		DO UPDATE SET end_state = excluded.end_state, kind = excluded.kind, version = excluded.version,
		run_version = excluded.run_version, detail = excluded.detail, created_at = excluded.created_at`,
		p.Agent, p.Subject, p.EndState, p.Kind, p.Version, p.RunVersion, p.Detail, ts(p.CreatedAt))
	return err
}

// DeletePendingPing drops the agent's pending ping on a subject, if any.
func (s *Store) DeletePendingPing(ctx context.Context, agent string, key core.SubjectKey) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM pending_pings WHERE agent = ? AND subject = ?", agent, key)
	return err
}

// PendingPings are every pending ping, oldest first.
func (s *Store) PendingPings(ctx context.Context) ([]PendingPing, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent, subject, end_state, kind, version, run_version, detail,
		created_at FROM pending_pings ORDER BY created_at, agent, subject`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PendingPing
	for rows.Next() {
		var p PendingPing
		var at int64
		if err := rows.Scan(&p.Agent, &p.Subject, &p.EndState, &p.Kind, &p.Version, &p.RunVersion, &p.Detail, &at); err != nil {
			return nil, err
		}
		p.CreatedAt = fromTS(at)
		out = append(out, p)
	}
	return out, rows.Err()
}

// OpenSnapshots are the stored snapshots of an origin's open subjects of one
// kind. Closed ones are skipped: they only grow, and a watch looks at open ones.
func (s *Store) OpenSnapshots(ctx context.Context, origin string, kind core.SubjectKind) ([]core.Snapshot, error) {
	return s.snapshots(ctx, `SELECT snapshot FROM subjects WHERE origin = ? AND kind = ?
		AND open AND snapshot != '' ORDER BY subject`, origin, string(kind))
}

// ClosedSnapshots are the stored snapshots of an origin's subjects of one kind
// closed at or after since.
func (s *Store) ClosedSnapshots(ctx context.Context, origin string, kind core.SubjectKind, since time.Time) ([]core.Snapshot, error) {
	return s.snapshots(ctx, `SELECT snapshot FROM subjects WHERE origin = ? AND kind = ?
		AND NOT open AND closed_at >= ? AND snapshot != '' ORDER BY subject`, origin, string(kind), ts(since))
}

func (s *Store) snapshots(ctx context.Context, query string, args ...any) ([]core.Snapshot, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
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
		snap, err := s.decodeSnapshot(js)
		if err != nil {
			return nil, err
		}
		out = append(out, snap)
	}
	return out, rows.Err()
}

// Produced reports whether a Jingles run made version of the subject: a call
// that landed and recorded the version it left (a push). A person's new version
// wakes a subject; a run's own does not.
func (s *Store) Produced(ctx context.Context, key core.SubjectKey, version string) (bool, error) {
	if version == "" {
		return false, nil
	}
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit WHERE subject = ? AND version = ? AND outcome = ?`,
		key, version, string(core.AuditOK)).Scan(&n)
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

// RunsQueued are the runs queued in [since, until) with an ID above after, by
// ID, at most limit; agent "" means every agent's. The jingles API pages with
// it, so a page boundary never skips or repeats a run.
func (s *Store) RunsQueued(ctx context.Context, since, until time.Time, agent string, after int64, limit int) ([]*core.Run, error) {
	return s.queryRuns(ctx, "SELECT "+runCols+` FROM runs WHERE created_at >= ? AND created_at < ?
		AND (? = '' OR agent = ?) AND id > ? ORDER BY id LIMIT ?`,
		ts(since), ts(until), agent, agent, after, limit)
}

// AuditBetween are the calls made in [since, until) after (afterRun, afterSeq),
// by run and seq, at most limit; agent "" means every agent's.
func (s *Store) AuditBetween(ctx context.Context, since, until time.Time, agent string, afterRun int64, afterSeq, limit int) ([]*core.AuditEntry, error) {
	return s.queryAudit(ctx, "SELECT "+auditCols+` FROM audit WHERE at >= ? AND at < ?
		AND (? = '' OR agent = ?) AND (run_id > ? OR (run_id = ? AND seq > ?))
		ORDER BY run_id, seq LIMIT ?`,
		ts(since), ts(until), agent, agent, afterRun, afterRun, afterSeq, limit)
}
