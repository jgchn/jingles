// Package store is the engine's state in SQLite on the PVC, through
// modernc.org/sqlite (pure Go, so the image stays static). It offers small typed
// accessors; the schema lives in schema.go as ordered migrations.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// Store is an open database.
type Store struct {
	db *sql.DB
	// Schemas give the schema of a stored snapshot's kind, from its origin's
	// adapter (engadapter.Registry.Schema), to read it with; nil reads none.
	Schemas func(key core.SubjectKey) (adapter.KindSchema, error)
}

// Open opens (creating if needed) the database at path and applies migrations.
// WAL lets the controller and api-proxy, two processes on one PVC, read while the
// other writes; busy_timeout makes a writer wait for the other instead of failing.
func Open(ctx context.Context, path string) (*Store, error) {
	q := url.Values{}
	for _, p := range []string{"busy_timeout(10000)", "journal_mode(WAL)", "foreign_keys(1)", "synchronous(NORMAL)"} {
		q.Add("_pragma", p)
	}
	q.Set("_txlock", "immediate") // take the write lock up front, so transactions never deadlock on upgrade
	db, err := sql.Open("sqlite", "file:"+path+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	// One connection per process: SQLite has one writer anyway, and in-process
	// callers then queue instead of hitting SQLITE_BUSY.
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	// Not fatal: a full volume is what retention frees, and the switch is tried
	// again at the next start.
	if err := s.incrementalAutoVacuum(ctx); err != nil {
		slog.Warn("switching the store to incremental auto_vacuum", "err", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Version is the number of migrations applied.
func (s *Store) Version(ctx context.Context) (int, error) {
	var v int
	err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v)
	return v, err
}

func (s *Store) migrate(ctx context.Context) error {
	v, err := s.Version(ctx)
	if err != nil {
		return err
	}
	if v > len(migrations) {
		return fmt.Errorf("database is at version %d, newer than this binary's %d", v, len(migrations))
	}
	for i := v; i < len(migrations); i++ {
		err := s.tx(ctx, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1))
			return err
		})
		if err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
	}
	return nil
}

func (s *Store) tx(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := f(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Times are stored as Unix nanoseconds, with 0 for the zero time.
func ts(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixNano()
}

func fromTS(n int64) time.Time {
	if n == 0 {
		return time.Time{}
	}
	return time.Unix(0, n).UTC()
}

// ErrNotFound is returned by getters when there is no such row.
var ErrNotFound = errors.New("not found")

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// Runs.

const runCols = `id, agent, subject, trigger, version, status, end_state, detail,
	agents_configmap, token_hash, pushed, cost_usd, error, created_at, started_at, ended_at`

func scanRun(row interface{ Scan(...any) error }) (*core.Run, error) {
	var r core.Run
	var status string
	var created, started, ended int64
	err := row.Scan(&r.ID, &r.Agent, &r.Subject, &r.Trigger, &r.Version,
		&status, &r.EndState, &r.Detail, &r.AgentsConfigMap, &r.TokenHash, &r.Pushed, &r.CostUSD,
		&r.Error, &created, &started, &ended)
	if err != nil {
		return nil, notFound(err)
	}
	r.Status = core.RunStatus(status)
	r.CreatedAt, r.StartedAt, r.EndedAt = fromTS(created), fromTS(started), fromTS(ended)
	return &r, nil
}

// CreateRun inserts r and sets its ID.
func (s *Store) CreateRun(ctx context.Context, r *core.Run) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO runs (agent, subject, trigger, version,
		status, end_state, detail, agents_configmap, token_hash, pushed, cost_usd, error, created_at,
		started_at, ended_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.Agent, r.Subject, r.Trigger, r.Version, string(r.Status),
		r.EndState, r.Detail, r.AgentsConfigMap, r.TokenHash, r.Pushed, r.CostUSD, r.Error,
		ts(r.CreatedAt), ts(r.StartedAt), ts(r.EndedAt))
	if err != nil {
		return err
	}
	r.ID, err = res.LastInsertId()
	return err
}

// UpdateRun writes every field of r but its identity (agent, subject,
// trigger, created_at), which never change, and pushed, which only MarkRunPushed
// sets: api-proxy may mark it while the controller holds an older copy.
func (s *Store) UpdateRun(ctx context.Context, r *core.Run) error {
	res, err := s.db.ExecContext(ctx, `UPDATE runs SET version = ?, status = ?, end_state = ?,
		detail = ?, agents_configmap = ?, token_hash = ?, cost_usd = ?, error = ?,
		started_at = ?, ended_at = ? WHERE id = ?`,
		r.Version, string(r.Status), r.EndState, r.Detail, r.AgentsConfigMap, r.TokenHash,
		r.CostUSD, r.Error, ts(r.StartedAt), ts(r.EndedAt), r.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) GetRun(ctx context.Context, id int64) (*core.Run, error) {
	return scanRun(s.db.QueryRowContext(ctx, "SELECT "+runCols+" FROM runs WHERE id = ?", id))
}

// RunByTokenHash finds the run a per-run token belongs to.
func (s *Store) RunByTokenHash(ctx context.Context, hash string) (*core.Run, error) {
	if hash == "" {
		return nil, ErrNotFound
	}
	return scanRun(s.db.QueryRowContext(ctx, "SELECT "+runCols+" FROM runs WHERE token_hash = ?", hash))
}

// ActiveRuns are queued or running, oldest first.
func (s *Store) ActiveRuns(ctx context.Context) ([]*core.Run, error) {
	return s.queryRuns(ctx, "SELECT "+runCols+" FROM runs WHERE status IN (?, ?) ORDER BY id",
		string(core.RunQueued), string(core.RunRunning))
}

// SubjectRuns are an agent's runs on a subject, newest first; agent "" means
// every agent's.
func (s *Store) SubjectRuns(ctx context.Context, key core.SubjectKey, agent string, limit int) ([]*core.Run, error) {
	return s.queryRuns(ctx, "SELECT "+runCols+` FROM runs WHERE subject = ?
		AND (? = '' OR agent = ?) ORDER BY id DESC LIMIT ?`, key, agent, agent, limit)
}

func (s *Store) queryRuns(ctx context.Context, query string, args ...any) ([]*core.Run, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*core.Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PutSubject stores a subject's newest snapshot.
func (s *Store) PutSubject(ctx context.Context, snap core.Snapshot, at time.Time) error {
	js, err := encodeSnapshot(snap)
	if err != nil {
		return err
	}
	k := snap.Key()
	_, err = s.db.ExecContext(ctx, `INSERT INTO subjects (subject, origin, kind, snapshot, open, closed_at,
		updated_at) VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT (subject) DO UPDATE SET
		snapshot = excluded.snapshot, open = excluded.open, closed_at = excluded.closed_at,
		updated_at = excluded.updated_at`,
		k, k.Origin, string(k.Kind), js, snap.Open(), ts(snap.ClosedTime()), ts(at))
	return err
}

// GetSubject returns a subject's newest snapshot, or ErrNotFound, also once
// retention dropped it.
func (s *Store) GetSubject(ctx context.Context, key core.SubjectKey) (core.Snapshot, error) {
	var js string
	err := s.db.QueryRowContext(ctx, "SELECT snapshot FROM subjects WHERE subject = ? AND snapshot != ''",
		key).Scan(&js)
	if err != nil {
		return nil, notFound(err)
	}
	return s.decodeSnapshot(js)
}

// AgentSubject is one agent's state on one subject.
type AgentSubject struct {
	Agent   string
	Subject core.SubjectKey
	// Snapshot is what the agent's triggers last compared against: the baseline
	// at first sight, then each snapshot it evaluated.
	Snapshot  core.Snapshot
	FirstSeen time.Time
	Rounds    int  // runs since a person last woke the subject
	Dormant   bool // no human activity for review.stale_after
	// HoldSince is when the current hold began (zero when not held), on
	// HoldVersion, for HoldTrigger.
	HoldSince   time.Time
	HoldVersion string
	HoldTrigger string
	LastVersion string // the subject's version at the agent's last successful run
	UpdatedAt   time.Time
}

// GetAgentSubject returns the agent's state on a subject, or ErrNotFound when the
// agent has never seen it (first sight).
func (s *Store) GetAgentSubject(ctx context.Context, agent string, key core.SubjectKey) (*AgentSubject, error) {
	a := AgentSubject{Agent: agent, Subject: key}
	var js string
	var first, holdSince, updated int64
	err := s.db.QueryRowContext(ctx, `SELECT snapshot, first_seen, rounds, dormant, hold_since,
		hold_version, hold_trigger, last_version, updated_at FROM agent_subjects
		WHERE agent = ? AND subject = ?`, agent, key).
		Scan(&js, &first, &a.Rounds, &a.Dormant, &holdSince, &a.HoldVersion, &a.HoldTrigger, &a.LastVersion, &updated)
	if err != nil {
		return nil, notFound(err)
	}
	if a.Snapshot, err = s.decodeSnapshot(js); err != nil {
		return nil, err
	}
	a.FirstSeen, a.HoldSince, a.UpdatedAt = fromTS(first), fromTS(holdSince), fromTS(updated)
	return &a, nil
}

// PutAgentSubject inserts or replaces the agent's state on a subject.
func (s *Store) PutAgentSubject(ctx context.Context, a *AgentSubject) error {
	js, err := encodeSnapshot(a.Snapshot)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO agent_subjects (agent, subject, snapshot,
		first_seen, rounds, dormant, hold_since, hold_version, hold_trigger, last_version, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (agent, subject) DO UPDATE SET
		snapshot = excluded.snapshot, first_seen = excluded.first_seen, rounds = excluded.rounds,
		dormant = excluded.dormant, hold_since = excluded.hold_since, hold_version = excluded.hold_version,
		hold_trigger = excluded.hold_trigger, last_version = excluded.last_version, updated_at = excluded.updated_at`,
		a.Agent, a.Subject, js, ts(a.FirstSeen), a.Rounds, a.Dormant,
		ts(a.HoldSince), a.HoldVersion, a.HoldTrigger, a.LastVersion, ts(a.UpdatedAt))
	return err
}

// HeldSubjects are the subjects an agent holds a run for, which the watch
// re-snapshots every cycle.
func (s *Store) HeldSubjects(ctx context.Context, agent string) ([]core.SubjectKey, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT subject FROM agent_subjects
		WHERE agent = ? AND hold_since != 0 ORDER BY subject`, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.SubjectKey
	for rows.Next() {
		var k core.SubjectKey
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		out = append(out, k)
	}
	return out, rows.Err()
}

// Audit.

const auditCols = `run_id, seq, at, agent, subject, action, method, path, summary, body,
	outcome, reason, marker, status, response_id, response_url, version`

// AppendAudit records a call as the run's next seq and sets e.Seq. The seq is
// assigned in the insert itself, so concurrent calls of one run never collide.
func (s *Store) AppendAudit(ctx context.Context, e *core.AuditEntry) error {
	return s.db.QueryRowContext(ctx, `INSERT INTO audit (`+auditCols+`)
		SELECT ?, COALESCE(MAX(seq), 0) + 1, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?
		FROM audit WHERE run_id = ? RETURNING seq`,
		e.RunID, ts(e.At), e.Agent, e.Subject, e.Action, e.Method, e.Path,
		e.Summary, e.Body, string(e.Outcome), e.Reason, e.Marker, e.Status, e.ResponseID,
		e.ResponseURL, e.Version, e.RunID).Scan(&e.Seq)
}

// SettleAudit records what became of a call: its outcome, reason, and the
// outside system's answer. The marker can be set here too, since it carries the seq.
func (s *Store) SettleAudit(ctx context.Context, e *core.AuditEntry) error {
	res, err := s.db.ExecContext(ctx, `UPDATE audit SET body = ?, outcome = ?, reason = ?, marker = ?,
		status = ?, response_id = ?, response_url = ?, version = ? WHERE run_id = ? AND seq = ?`,
		e.Body, string(e.Outcome), e.Reason, e.Marker, e.Status, e.ResponseID, e.ResponseURL, e.Version, e.RunID, e.Seq)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// RunAudit is a run's calls in order.
func (s *Store) RunAudit(ctx context.Context, runID int64) ([]*core.AuditEntry, error) {
	return s.queryAudit(ctx, "SELECT "+auditCols+" FROM audit WHERE run_id = ? ORDER BY seq", runID)
}

// SubjectAudit is an agent's calls of one action on a subject, newest first;
// agent or action "" means every one. Scopes' audit fetches and the idempotency
// check read it.
func (s *Store) SubjectAudit(ctx context.Context, key core.SubjectKey, agent, action string) ([]*core.AuditEntry, error) {
	return s.queryAudit(ctx, "SELECT "+auditCols+` FROM audit WHERE subject = ?
		AND (? = '' OR agent = ?) AND (? = '' OR action = ?) ORDER BY at DESC, run_id DESC, seq DESC`,
		key, agent, agent, action, action)
}

// UnsettledAudit are calls still pending or unknown, which startup settles by
// looking for their markers.
func (s *Store) UnsettledAudit(ctx context.Context) ([]*core.AuditEntry, error) {
	return s.queryAudit(ctx, "SELECT "+auditCols+" FROM audit WHERE outcome IN (?, ?) ORDER BY run_id, seq",
		string(core.AuditPending), string(core.AuditUnknown))
}

func (s *Store) queryAudit(ctx context.Context, query string, args ...any) ([]*core.AuditEntry, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*core.AuditEntry
	for rows.Next() {
		var e core.AuditEntry
		var at int64
		var outcome string
		if err := rows.Scan(&e.RunID, &e.Seq, &at, &e.Agent, &e.Subject,
			&e.Action, &e.Method, &e.Path, &e.Summary, &e.Body, &outcome, &e.Reason, &e.Marker,
			&e.Status, &e.ResponseID, &e.ResponseURL, &e.Version); err != nil {
			return nil, err
		}
		e.At, e.Outcome = fromTS(at), core.AuditOutcome(outcome)
		out = append(out, &e)
	}
	return out, rows.Err()
}

// RecordPing notes a ping of kind on a subject's version. It returns false when
// one was already sent, so each kind goes out once per version.
func (s *Store) RecordPing(ctx context.Context, kind string, key core.SubjectKey, version string, at time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO pings (kind, subject, version, sent_at)
		VALUES (?, ?, ?, ?) ON CONFLICT DO NOTHING`, kind, key, version, ts(at))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ForgetPing undoes RecordPing, for a ping that could not go out after all.
func (s *Store) ForgetPing(ctx context.Context, kind string, key core.SubjectKey, version string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM pings WHERE kind = ? AND subject = ? AND version = ?", kind, key, version)
	return err
}

// GetScriptState returns a script agent's stored decision for a subject's
// version, as the JSON it wrote, or ErrNotFound.
func (s *Store) GetScriptState(ctx context.Context, agent string, key core.SubjectKey, version string) (json.RawMessage, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM script_state WHERE agent = ? AND subject = ?
		AND version = ?`, agent, key, version).Scan(&v)
	if err != nil {
		return nil, notFound(err)
	}
	return json.RawMessage(v), nil
}

// PutScriptState stores a script agent's decision for a subject's version.
func (s *Store) PutScriptState(ctx context.Context, agent string, key core.SubjectKey, version string, value json.RawMessage, at time.Time) error {
	if !json.Valid(value) {
		return errors.New("script state must be JSON")
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO script_state (agent, subject, version, value, updated_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (agent, subject, version) DO UPDATE SET
		value = excluded.value, updated_at = excluded.updated_at`,
		agent, key, version, string(value), ts(at))
	return err
}

// GetKV returns a stored value, or ErrNotFound.
func (s *Store) GetKV(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM kv WHERE key = ?", key).Scan(&v)
	return v, notFound(err)
}

func (s *Store) SetKV(ctx context.Context, key, value string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO kv (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, ts(at))
	return err
}
