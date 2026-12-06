package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
)

// Records: each connection's small document store (adapter.Records), which
// holds what an adapter keeps of its own, such as review drafts.

// recordsMigration is migration 12: records replace review delivery's tables.
// Each draft and feedback row becomes a record of the connection its subject
// is on, in the collections and JSON review delivery's adapter reads; times
// keep milliseconds.
// subjectkeys.go appends it, since migrations run in the order files' init
// functions append them.
const recordsMigration = `
CREATE TABLE records (
	connection TEXT    NOT NULL,
	collection TEXT    NOT NULL,
	id         TEXT    NOT NULL,
	value      TEXT    NOT NULL, -- JSON
	revision   INTEGER NOT NULL,
	PRIMARY KEY (connection, collection, id)
);

INSERT INTO records (connection, collection, id, value, revision)
	SELECT substr(subject, 1, instr(subject, '/') - 1), 'review_drafts', CAST(id AS TEXT), json_object(
		'id', id, 'run_id', run_id, 'agent', agent, 'subject', subject, 'commit_id', commit_id,
		'event', event, 'body', body, 'comments', json(comments), 'mode', mode, 'status', status,
		'review_id', review_id, 'marker', marker, 'error', error,
		'created', strftime('%Y-%m-%dT%H:%M:%fZ', created_at / 1e9, 'unixepoch'),
		'updated', strftime('%Y-%m-%dT%H:%M:%fZ', updated_at / 1e9, 'unixepoch')), 1
	FROM review_drafts;

-- Each connection's next draft id continues its own.
INSERT INTO records (connection, collection, id, value, revision)
	SELECT substr(subject, 1, instr(subject, '/') - 1), 'counters', 'review_drafts', CAST(max(id) AS TEXT), 1
	FROM review_drafts GROUP BY 1;

INSERT INTO records (connection, collection, id, value, revision)
	SELECT substr(subject, 1, instr(subject, '/') - 1), 'feedback',
		printf('%d-%d', draft_id, row_number() OVER (PARTITION BY draft_id ORDER BY id) - 1), json_object(
		'agent', agent, 'run_id', run_id, 'draft_id', draft_id, 'subject', subject, 'path', path,
		'line', line, 'finding', finding, 'signal', signal,
		'at', strftime('%Y-%m-%dT%H:%M:%fZ', created_at / 1e9, 'unixepoch')), 1
	FROM review_feedback;

DROP TABLE review_feedback;
DROP TABLE review_drafts;
`

// ErrConflict is a record write whose revision is not the stored one.
var ErrConflict = errors.New("revision conflict")

// GetRecord is connection conn's record, or ErrNotFound.
func (s *Store) GetRecord(ctx context.Context, conn, collection, id string) (adapter.Record, error) {
	r := adapter.Record{Collection: collection, ID: id}
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value, revision FROM records
		WHERE connection = ? AND collection = ? AND id = ?`, conn, collection, id).Scan(&value, &r.Revision)
	if err != nil {
		return adapter.Record{}, notFound(err)
	}
	r.Value = json.RawMessage(value)
	return r, nil
}

// PutRecord writes r for conn if the stored revision is r.Revision (0: none is
// stored), and returns it at its new revision; else ErrConflict.
func (s *Store) PutRecord(ctx context.Context, conn string, r adapter.Record) (adapter.Record, error) {
	if !json.Valid(r.Value) {
		return adapter.Record{}, fmt.Errorf("record %s/%s: the value is not JSON", r.Collection, r.ID)
	}
	var res sql.Result
	var err error
	if r.Revision == 0 {
		res, err = s.db.ExecContext(ctx, `INSERT INTO records (connection, collection, id, value, revision)
			VALUES (?, ?, ?, ?, 1) ON CONFLICT DO NOTHING`, conn, r.Collection, r.ID, string(r.Value))
	} else {
		res, err = s.db.ExecContext(ctx, `UPDATE records SET value = ?, revision = revision + 1
			WHERE connection = ? AND collection = ? AND id = ? AND revision = ?`,
			string(r.Value), conn, r.Collection, r.ID, r.Revision)
	}
	if err != nil {
		return adapter.Record{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return adapter.Record{}, err
	}
	if n != 1 {
		return adapter.Record{}, fmt.Errorf("record %s/%s: %w", r.Collection, r.ID, ErrConflict)
	}
	r.Revision++
	return r, nil
}

// DeleteRecord deletes conn's record at revision: ErrConflict when it is at
// another, nil when there is none.
func (s *Store) DeleteRecord(ctx context.Context, conn, collection, id string, revision int64) error {
	return s.tx(ctx, func(tx *sql.Tx) error {
		var rev int64
		err := tx.QueryRowContext(ctx, `SELECT revision FROM records WHERE connection = ? AND collection = ? AND id = ?`,
			conn, collection, id).Scan(&rev)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return err
		case rev != revision:
			return fmt.Errorf("record %s/%s: %w", collection, id, ErrConflict)
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM records WHERE connection = ? AND collection = ? AND id = ?`,
			conn, collection, id)
		return err
	})
}

// ListRecords is every record of conn's collection, by id.
func (s *Store) ListRecords(ctx context.Context, conn, collection string) ([]adapter.Record, error) {
	return s.queryRecords(ctx, collection, `SELECT id, value, revision FROM records
		WHERE connection = ? AND collection = ? ORDER BY id`, conn, collection)
}

// FindRecords is the records of conn's collection whose value has field equal to
// value (a string, number, or bool), by id. SQLite compares them as SQL values,
// so a number matches whether it is written 3 or 3.0.
func (s *Store) FindRecords(ctx context.Context, conn, collection, field string, value any) ([]adapter.Record, error) {
	if !adapter.ValidRecordField(field) {
		return nil, fmt.Errorf("record field %q", field)
	}
	v, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	return s.queryRecords(ctx, collection, `SELECT id, value, revision FROM records
		WHERE connection = ? AND collection = ? AND json_extract(value, ?) = json_extract(?, '$') ORDER BY id`,
		conn, collection, "$."+field, string(v))
}

func (s *Store) queryRecords(ctx context.Context, collection, query string, args ...any) ([]adapter.Record, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []adapter.Record{}
	for rows.Next() {
		r := adapter.Record{Collection: collection}
		var value string
		if err := rows.Scan(&r.ID, &value, &r.Revision); err != nil {
			return nil, err
		}
		r.Value = json.RawMessage(value)
		out = append(out, r)
	}
	return out, rows.Err()
}

// FeedbackFor is an agent's feedback (adapter.FeedbackCollection, on every
// connection) from since on, newest first, for the context of its next run.
func (s *Store) FeedbackFor(ctx context.Context, agent string, since time.Time) ([]adapter.Feedback, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT value FROM records
		WHERE collection = ? AND json_extract(value, '$.agent') = ? ORDER BY rowid DESC`, adapter.FeedbackCollection, agent)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []adapter.Feedback
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		var f adapter.Feedback
		if err := json.Unmarshal([]byte(value), &f); err != nil {
			return nil, fmt.Errorf("feedback record: %w", err)
		}
		if !f.At.Before(since) {
			out = append(out, f)
		}
	}
	slices.SortStableFunc(out, func(a, b adapter.Feedback) int { return b.At.Compare(a.At) })
	return out, rows.Err()
}
