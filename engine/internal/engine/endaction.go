package engine

import (
	"context"
	"fmt"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/k8s"
)

// endAction carries out the do: of the state a run ended in, through the adapter
// of the subject's connection. Its grant entry is checked again here, since the
// grant can change after the agent file loaded. It acts only on an open subject
// of its kind; the adapter decides whether it waits for me (GitHub's manual mode).
// One whose adapter cannot be reached waits for it (Store.SetEndActionDue), and
// applyWaitingEnds carries it out once the connection is back. It reports
// whether the action waits.
func (e *Engine) endAction(ctx context.Context, cfg *config.Config, a *agentfile.Agent, r *core.Run, state string, snap core.Snapshot) (waits bool) {
	end := a.Ends[state]
	if end == nil || end.Do == "" {
		return false
	}
	act := end.Action
	key := r.Subject
	err := func() error {
		if !grants(cfg, a.Name, key.Origin, act.Grant) {
			e.alert(ctx, "config", fmt.Sprintf("%s: ends.%s.do: %s needs %s in its grant; skipped on %s", a.Name, state, end.Do, act.Grant, key), &key)
			return nil
		}
		if key.Kind != act.Kind || !isOpen(snap.CEL()) {
			return nil
		}
		h, err := e.d.Sources.Handle(ctx, key.Origin)
		if err != nil {
			return err
		}
		actor, ok := adapter.As[adapter.EndActor](h)
		if !ok {
			e.alert(ctx, "config", fmt.Sprintf("%s: ends.%s.do: connection %s has no end actions; %s skipped", a.Name, state, key.Origin, end.Do), &key)
			return nil
		}
		return actor.Do(ctx, end.Do, adapterRun(cfg, a, r), snap)
	}()
	if engadapter.Unavailable(err) {
		e.d.Log.Warn("an end action waits for its adapter", "run", r.ID, "subject", key, "end", state, "err", err)
		if err := e.d.Store.SetEndActionDue(ctx, r.ID, state); err != nil {
			e.d.Log.Error("recording an end action that waits", "run", r.ID, "err", err)
		}
		return true
	}
	e.pollAlerts(ctx, key.Origin, err)
	return false
}

// endActionDone records that run id's end action no longer waits.
func (e *Engine) endActionDone(ctx context.Context, id int64) {
	if err := e.d.Store.SetEndActionDue(ctx, id, ""); err != nil {
		e.d.Log.Error("recording an end action as carried out", "run", id, "err", err)
	}
}

// adapterRun is r as its connection's adapter sees it.
func adapterRun(cfg *config.Config, a *agentfile.Agent, r *core.Run) adapter.Run {
	run := adapter.Run{ID: r.ID, Agent: r.Agent, Subject: r.Subject, Version: r.Version, Checkout: a.Checkout}
	if a.Runtime == core.RuntimeClaude && a.Checkout != core.CheckoutNone {
		run.Worktree = k8s.WorktreeDir(cfg.Cluster.DataDir, r.Subject)
	}
	return run
}
