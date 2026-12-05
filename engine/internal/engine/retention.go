package engine

import (
	"context"
	"errors"
	"os"
	"strconv"
	"time"

	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/k8s"
	"github.com/jgchn/jingles/engine/internal/store"
)

const (
	// RetainEvery is how often the retention pass runs. When it last ran is kept
	// in the store, so restarts do not run it again.
	RetainEvery  = 24 * time.Hour
	kvRetainedAt = "retention-ran-at"
)

// retained is what one retention pass removed.
type retained struct {
	runDirs, audit, snapshots, subjects int64
}

// retain is the daily retention pass: run dirs, audit entries, closed subjects'
// snapshots, and then their pings and agents' state, each past its window in
// config.yaml retention:. Nothing of an active run is touched: not its dir, not
// its audit, not its subject. Freed pages go back to the file system.
func (e *Engine) retain(ctx context.Context, cfg *config.Config) {
	now := e.now()
	if v, err := e.d.Store.GetKV(ctx, kvRetainedAt); err == nil {
		if at, err := time.Parse(time.RFC3339Nano, v); err == nil && now.Sub(at) < RetainEvery {
			return
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		e.d.Log.Warn("reading when retention last ran", "err", err)
		return
	}
	// Recorded first: a pass that keeps failing waits a day, not a cycle.
	if err := e.d.Store.SetKV(ctx, kvRetainedAt, now.UTC().Format(time.RFC3339Nano), now); err != nil {
		e.d.Log.Warn("recording the retention pass", "err", err)
		return
	}
	active, err := e.d.Store.ActiveRuns(ctx)
	if err != nil {
		e.d.Log.Warn("retention: listing active runs", "err", err)
		return
	}
	busy := map[core.SubjectKey]bool{}
	for _, r := range active {
		busy[r.Subject] = true
	}
	var out retained
	var errs []error
	if d := time.Duration(cfg.Retention.RunDirs); d > 0 {
		n, err := e.retainRunDirs(ctx, cfg, now.Add(-d))
		out.runDirs, errs = n, append(errs, err)
	}
	if d := time.Duration(cfg.Retention.Audit); d > 0 {
		n, err := e.d.Store.PruneAudit(ctx, now.Add(-d))
		out.audit, errs = n, append(errs, err)
	}
	errs = append(errs, e.retainSubjects(ctx, cfg, now, busy, &out))
	errs = append(errs, e.d.Store.IncrementalVacuum(ctx))
	if err := errors.Join(errs...); err != nil {
		e.d.Log.Warn("retention", "err", err)
	}
	e.d.Log.Info("retention", "run_dirs", out.runDirs, "audit", out.audit,
		"snapshots_dropped", out.snapshots, "subjects_forgotten", out.subjects)
}

// retainRunDirs removes the dirs of runs that ended before cutoff. A dir with no
// run (its row lost) goes by its own age.
func (e *Engine) retainRunDirs(ctx context.Context, cfg *config.Config, cutoff time.Time) (int64, error) {
	entries, err := os.ReadDir(k8s.RunsDir(cfg.Cluster.DataDir))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var n int64
	var errs []error
	for _, en := range entries {
		id, err := strconv.ParseInt(en.Name(), 10, 64)
		if err != nil || !en.IsDir() {
			continue
		}
		var ended time.Time
		switch r, err := e.d.Store.GetRun(ctx, id); {
		case errors.Is(err, store.ErrNotFound):
			if fi, err := en.Info(); err == nil {
				ended = fi.ModTime()
			}
		case err != nil:
			errs = append(errs, err)
			continue
		case r.Status.Active():
			continue
		default:
			ended = later(r.CreatedAt, r.EndedAt)
		}
		if ended.IsZero() || !ended.Before(cutoff) {
			continue
		}
		if err := k8s.RemoveRunDir(cfg.Cluster.DataDir, id); err != nil {
			errs = append(errs, err)
			continue
		}
		n++
	}
	return n, errors.Join(errs...)
}

// retainSubjects drops the snapshots of subjects closed longer than any agent
// watches closed ones (the longest closed_within), and forgets subjects closed
// longer than retention.closed_state. Without a current agent set the watch
// windows are unknown, so snapshots stay.
func (e *Engine) retainSubjects(ctx context.Context, cfg *config.Config, now time.Time, busy map[core.SubjectKey]bool, out *retained) error {
	closed, err := e.d.Store.ClosedSubjects(ctx)
	if err != nil {
		return err
	}
	snapWindow := time.Duration(-1)
	if _, set := e.d.Agents.Current(); set != nil {
		var watching []*agentfile.Agent
		for _, a := range set.Agents {
			if a.Source != nil {
				watching = append(watching, a)
			}
		}
		snapWindow = closedWithin(watching)
	}
	state := time.Duration(cfg.Retention.ClosedState)
	var errs []error
	for _, c := range closed {
		if busy[c.Key] {
			continue
		}
		age := now.Sub(c.ClosedAt)
		switch {
		case state > 0 && age > state:
			if err := e.d.Store.ForgetSubject(ctx, c.Key); err != nil {
				errs = append(errs, err)
				continue
			}
			out.subjects++
		case !c.Dropped && snapWindow >= 0 && age > snapWindow:
			if err := e.d.Store.DropSnapshots(ctx, c); err != nil {
				errs = append(errs, err)
				continue
			}
			out.snapshots++
		}
	}
	return errors.Join(errs...)
}
