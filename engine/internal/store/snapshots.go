package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// Snapshots are stored in their wire form (rpc.Wire), which the controller reads
// back with its kind's schema, so it needs no adapter's code to read any
// adapter's snapshot: they come back as *rpc.Snapshot, whose CEL has the Go
// types the adapter's own gave. Their generic fields are columns too, so
// retention and listings never read the JSON.
//
// A snapshot stored before the wire form (core.EncodeSnapshot's type and value)
// reads as ErrLegacySnapshot until its adapter migrates it (LegacySnapshots,
// RewriteSnapshot), since only the adapter's code can read it.

// ErrLegacySnapshot is a snapshot stored before the wire form, which its
// adapter has not migrated yet.
var ErrLegacySnapshot = errors.New("snapshot stored before the wire form, not yet migrated by its adapter")

func encodeSnapshot(snap core.Snapshot) (string, error) {
	if snap == nil {
		return "", nil
	}
	w, err := rpc.Encode(snap)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(w)
	return string(b), err
}

func decodeSnapshot(s string) (core.Snapshot, error) {
	if s == "" {
		return nil, nil
	}
	var w rpc.Wire
	if err := json.Unmarshal([]byte(s), &w); err != nil {
		return nil, err
	}
	// The old form has a type and a value, and no key.
	if w.Key.IsZero() {
		return nil, fmt.Errorf("a stored %s snapshot: %w", w.Type, ErrLegacySnapshot)
	}
	schema, err := schemaOf(w.Key)
	if err != nil {
		return nil, err
	}
	return rpc.DecodeSnapshot(w, schema)
}

// schemaOf is the schema of key's kind, from its origin's adapter.
func schemaOf(key core.SubjectKey) (adapter.KindSchema, error) {
	name := adapter.ForConnection(key.Origin)
	info, ok := adapter.Lookup(name)
	if !ok {
		return adapter.KindSchema{}, fmt.Errorf("subject %s: no adapter for origin %s", key, key.Origin)
	}
	schema, ok := info.Kind(key.Kind)
	if !ok {
		return adapter.KindSchema{}, fmt.Errorf("subject %s: adapter %s has no kind %s", key, name, key.Kind)
	}
	return schema, nil
}

// LegacySnapshot is one stored snapshot in the form before the wire form.
type LegacySnapshot struct {
	// Agent is the agent whose state on Subject holds it; "" for the subject's
	// shared snapshot.
	Agent   string
	Subject core.SubjectKey
	// Stored is the snapshot as stored: what core.DecodeSnapshot reads.
	Stored string
}

// legacy matches a row whose snapshot has no wire key.
const legacy = `snapshot != '' AND json_type(snapshot, '$.key') IS NULL`

// LegacySnapshots are origin's snapshots stored before the wire form, shared
// and per agent.
func (s *Store) LegacySnapshots(ctx context.Context, origin string) ([]LegacySnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT '', subject, snapshot FROM subjects WHERE origin = ? AND `+legacy+`
		UNION ALL SELECT agent, subject, snapshot FROM agent_subjects
		WHERE substr(subject, 1, length(?) + 1) = ? || '/' AND `+legacy+` ORDER BY 2, 1`, origin, origin, origin)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []LegacySnapshot
	for rows.Next() {
		var l LegacySnapshot
		if err := rows.Scan(&l.Agent, &l.Subject, &l.Stored); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// RewriteSnapshot stores l's snapshot again as snap, its adapter's reading of
// it, in the wire form; a row that changed since it was listed is left as it is.
func (s *Store) RewriteSnapshot(ctx context.Context, l LegacySnapshot, snap core.Snapshot) error {
	if snap == nil || snap.Key() != l.Subject {
		return fmt.Errorf("subject %s: its stored snapshot was read as another subject's", l.Subject)
	}
	js, err := encodeSnapshot(snap)
	if err != nil {
		return err
	}
	if l.Agent == "" {
		_, err = s.db.ExecContext(ctx, "UPDATE subjects SET snapshot = ? WHERE subject = ? AND snapshot = ?", js, l.Subject, l.Stored)
	} else {
		_, err = s.db.ExecContext(ctx, "UPDATE agent_subjects SET snapshot = ? WHERE agent = ? AND subject = ? AND snapshot = ?",
			js, l.Agent, l.Subject, l.Stored)
	}
	return err
}
