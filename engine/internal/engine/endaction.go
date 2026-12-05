package engine

import (
	"context"
	"fmt"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/k8s"
)

// endAction carries out the do: of the state a run ended in, through the adapter
// of the subject's connection. Its grant entry is checked again here, since the
// grant can change after the agent file loaded. Like every other write it waits
// for me in manual mode, and it acts only on an open subject of its kind.
func (e *Engine) endAction(ctx context.Context, cfg *config.Config, a *agentfile.Agent, r *core.Run, state string, snap core.Snapshot) {
	end := a.Ends[state]
	if end == nil || end.Do == "" {
		return
	}
	act := agentfile.EndActions[end.Do]
	key := r.Subject
	if !grants(cfg, a.Name, key.Origin, act.Grant) {
		e.alert(ctx, "config", fmt.Sprintf("%s: ends.%s.do: %s needs %s in its grant; skipped on %s", a.Name, state, end.Do, act.Grant, key), &key)
		return
	}
	if key.Kind != act.Kind || !isOpen(snap.CEL()) || cfg.PostingMode(key.Origin, author(snap)) != config.ModeAuto {
		return
	}
	h, err := e.d.Sources.Handle(ctx, key.Origin)
	if err != nil {
		e.alert(ctx, "config", fmt.Sprintf("%s: ends.%s.do: %s on %s: %v", a.Name, state, end.Do, key, err), &key)
		return
	}
	actor, ok := h.(adapter.EndActor)
	if !ok {
		e.alert(ctx, "config", fmt.Sprintf("%s: ends.%s.do: connection %s has no end actions; %s skipped", a.Name, state, key.Origin, end.Do), &key)
		return
	}
	e.pollAlerts(ctx, key.Origin, actor.Do(ctx, end.Do, adapterRun(cfg, a, r), snap))
}

// adapterRun is r as its connection's adapter sees it.
func adapterRun(cfg *config.Config, a *agentfile.Agent, r *core.Run) adapter.Run {
	run := adapter.Run{ID: r.ID, Agent: r.Agent, Subject: r.Subject, Version: r.Version, Checkout: a.Checkout}
	if a.Runtime == core.RuntimeClaude && a.Checkout != core.CheckoutNone {
		run.Worktree = k8s.WorktreeDir(cfg.Cluster.DataDir, r.Subject)
	}
	return run
}
