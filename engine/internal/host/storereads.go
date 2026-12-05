// Package host is the controller's side of adapter.Host: what it answers an
// adapter's calls with.
package host

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

// StoreReads is a Host's adapter.StoreReader over the store: windows of at most
// adapter.MaxReadWindow, pages of at most adapter.MaxReadRows, and rows cut to
// what StoreReader promises. Only the jingles connection may read the store,
// so a zero StoreReads (no Store) refuses every read, and a Host embeds one
// with its Store for that connection alone.
type StoreReads struct {
	Store *store.Store
}

var _ adapter.StoreReader = StoreReads{}

var errNoReads = errors.New("this connection may not read the engine's store")

func (r StoreReads) check(since, until time.Time, limit int) error {
	switch w := until.Sub(since); {
	case r.Store == nil:
		return errNoReads
	case w <= 0 || w > adapter.MaxReadWindow:
		return fmt.Errorf("a store read's window is more than 0 and at most %s, not %s", adapter.MaxReadWindow, w)
	case limit < 1 || limit > adapter.MaxReadRows:
		return fmt.Errorf("a store read's limit is 1 to %d, not %d", adapter.MaxReadRows, limit)
	}
	return nil
}

func (r StoreReads) RunsQueued(ctx context.Context, since, until time.Time, agent string, after int64, limit int) ([]*core.Run, error) {
	if err := r.check(since, until, limit); err != nil {
		return nil, err
	}
	runs, err := r.Store.RunsQueued(ctx, since, until, agent, after, limit)
	for _, run := range runs {
		run.TokenHash, run.AgentsConfigMap, run.Version = "", "", ""
	}
	return runs, err
}

func (r StoreReads) AuditBetween(ctx context.Context, since, until time.Time, agent string, afterRun int64, afterSeq, limit int) ([]*core.AuditEntry, error) {
	if err := r.check(since, until, limit); err != nil {
		return nil, err
	}
	es, err := r.Store.AuditBetween(ctx, since, until, agent, afterRun, afterSeq, limit)
	for i, e := range es {
		es[i] = &core.AuditEntry{
			RunID: e.RunID, Seq: e.Seq, At: e.At, Agent: e.Agent, Subject: e.Subject, Action: e.Action,
			Summary: e.Summary, Outcome: e.Outcome, Reason: e.Reason, Status: e.Status, ResponseURL: e.ResponseURL,
		}
	}
	return es, err
}

func (r StoreReads) SubjectLabel(ctx context.Context, key core.SubjectKey) (string, string, error) {
	if r.Store == nil {
		return "", "", errNoReads
	}
	snap, err := r.Store.GetSubject(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return "", "", fmt.Errorf("subject %s: %w", key, adapter.ErrNotFound)
	}
	if err != nil {
		return "", "", err
	}
	return snap.Label(), snap.URL(), nil
}
