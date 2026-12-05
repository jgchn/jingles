package engine

import (
	"context"
	"fmt"
	"slices"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
)

// discover hears from the adapters (Connections.Discover). When one reported
// something new, config.yaml's connections and the agent files are checked
// again (Recheck) before anything acts on it. An adapter that went down or was
// refused is alerted once, and its connection waits: its sources are not
// polled and its runs do not start, while its ends wait (applyWaitingEnds).
// Each connection whose adapter answers and that passed its check is then
// connected, once per time it comes up.
func (e *Engine) discover(ctx context.Context) {
	events := e.d.Sources.Discover(ctx)
	if len(events) > 0 && e.d.Recheck != nil {
		e.d.Recheck(ctx)
	}
	for _, ev := range events {
		if ev.Err == nil {
			e.d.Log.Info("adapter reported", "connection", ev.Conn)
			continue
		}
		e.ready[ev.Conn] = false
		// Its own kind, so another connection's outage does not mute it.
		e.alert(ctx, "adapter-"+ev.Conn, fmt.Sprintf("Connection %s waits: %v", ev.Conn, ev.Err), nil)
	}
	cfg := e.d.Config()
	for _, conn := range cfg.Origins() {
		switch {
		case e.d.Sources.Available(conn) != nil || cfg.Off(conn) != nil:
			e.ready[conn] = false
		case !e.ready[conn]:
			e.ready[conn] = e.connect(ctx, cfg, conn)
		}
	}
}

// connect readies a connection whose adapter came up, before any of its runs
// starts: its stored snapshots are migrated to the wire form, and its Upkeep,
// if its adapter has one, settles its own work. It reports whether both did; a
// failure is alerted and tried again on the next Step.
func (e *Engine) connect(ctx context.Context, cfg *config.Config, conn string) bool {
	if !e.migrateSnapshots(ctx, conn) {
		return false
	}
	if info, _ := e.d.Registry.Info(cfg.Adapters()[conn]); !slices.Contains(info.Capabilities, adapter.CapUpkeep) {
		return true
	}
	h, err := e.d.Sources.Handle(ctx, conn)
	if err != nil {
		e.adapterAlerts(ctx, conn, nil, err)
		return false
	}
	if u, ok := adapter.As[adapter.Upkeep](h); ok {
		if err := u.Reconcile(ctx); err != nil {
			e.alert(ctx, "reconcile", fmt.Sprintf("Reconciling connection %s failed: %v", conn, err), nil)
			return false
		}
	}
	return true
}

// applyWaitingEnds carries out what waited for a connection to be ready: the
// ends of succeeded runs on it (applyMissedEnds), and the end actions its
// adapter could not take when their runs ended.
func (e *Engine) applyWaitingEnds(ctx context.Context, cfg *config.Config) {
	if err := e.applyMissedEnds(ctx, cfg); err != nil {
		e.d.Log.Error("carrying out missed ends", "err", err)
	}
	runs, states, err := e.d.Store.EndActionsDue(ctx)
	if err != nil {
		e.d.Log.Error("listing end actions that wait", "err", err)
		return
	}
	for i, r := range runs {
		if !e.ready[r.Subject.Origin] {
			continue
		}
		var a *agentfile.Agent
		if p := e.setFor(r); p.set != nil {
			a = p.set.Agents[r.Agent]
		}
		snap, err := e.subject(ctx, r.Subject)
		if a == nil || err != nil {
			e.d.Log.Warn("an end action whose agent or subject is gone", "run", r.ID, "agent", r.Agent, "err", err)
			e.endActionDone(ctx, r.ID)
			continue
		}
		e.d.Log.Info("carrying out an end action that waited", "run", r.ID, "agent", r.Agent, "subject", r.Subject, "end", states[i])
		if !e.endAction(ctx, cfg, a, r, states[i], e.forAgent(ctx, cfg, a, snap)) {
			e.endActionDone(ctx, r.ID)
		}
	}
}
