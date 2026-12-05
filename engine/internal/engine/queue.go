package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

// TriggerNext is the trigger of a run another agent's end handed the subject to.
const TriggerNext = "next"

// queue queues a run of a on the subject, unless one is queued already (it will
// see the newest head when it starts). An agent that used its rounds ends stuck
// instead, and a gate that says no queues nothing.
func (e *Engine) queue(ctx context.Context, cfg *config.Config, p pinned, a *agentfile.Agent, st *store.AgentSubject, marks *store.Marks, snap core.Snapshot, trigger string) error {
	key := snap.Key()
	runs, err := e.d.Store.SubjectRuns(ctx, key, a.Name, 5)
	if err != nil {
		return err
	}
	if i := slices.IndexFunc(runs, func(r *core.Run) bool { return r.Status == core.RunQueued }); i >= 0 {
		// A change to a subject whose first-sight run still waits makes it the
		// change's run, which starts sooner (startRank), as today's queue promoted it.
		if q := runs[i]; q.Trigger == agentfile.FirstSight && trigger != agentfile.FirstSight {
			return e.d.Store.SetRunTrigger(ctx, q.ID, trigger)
		}
		return nil
	}
	if a.Rounds > 0 && st.Rounds >= a.Rounds {
		detail := fmt.Sprintf("%d of %d rounds used", st.Rounds, a.Rounds)
		return e.applyEnd(ctx, cfg, p, a, st, snap, nil, a.Stuck, detail)
	}
	if a.Gate != "" {
		yes, err := e.gate(ctx, p, a, snap)
		if err != nil {
			e.alert(ctx, "llm", fmt.Sprintf("The gate of %s on %s failed: %v", a.Name, key, err), &key)
			return errors.Join(errGate, err)
		}
		if !yes {
			e.d.Log.Info("gate said no", "agent", a.Name, "subject", key, "trigger", trigger)
			return nil
		}
	}
	r := &core.Run{
		Agent: a.Name, Subject: key, Trigger: trigger, Version: snap.Version(),
		Status: core.RunQueued, AgentsConfigMap: p.name, CreatedAt: e.now(),
	}
	if err := e.d.Store.CreateRun(ctx, r); err != nil {
		return err
	}
	st.Rounds++
	marks.ActiveAt = e.now()
	e.d.Log.Info("queued", "run", r.ID, "agent", a.Name, "subject", key, "trigger", trigger)
	return nil
}

func (e *Engine) gate(ctx context.Context, p pinned, a *agentfile.Agent, snap core.Snapshot) (bool, error) {
	criteria, ok := p.set.Criteria(a.Gate)
	if !ok {
		return false, fmt.Errorf("criteria file %s is not in the agent set", a.Gate)
	}
	if e.d.Gate == nil {
		return false, errors.New("no LLM client for gates")
	}
	return e.d.Gate.Gate(ctx, criteria, snap.CEL())
}

// applyEnd carries out end state of a on the subject, if its if: holds: a ping of
// its kind for the head, and a hand-off to the next agent. run is nil for the
// stuck end of an agent out of rounds.
func (e *Engine) applyEnd(ctx context.Context, cfg *config.Config, p pinned, a *agentfile.Agent, st *store.AgentSubject, snap core.Snapshot, run *core.Run, state, detail string) error {
	end := a.Ends[state]
	if end == nil {
		return nil
	}
	if !e.endHolds(ctx, cfg, a, st, snap, end) {
		return nil
	}
	head, runHead := snap.Version(), ""
	if run != nil {
		head = run.Version
		pushed, err := e.pushedHead(ctx, run)
		if err != nil {
			return err
		}
		if pushed != "" && pushed != head {
			head, runHead = pushed, run.Version
		}
	}
	if end.Ping != "" {
		err := e.d.Store.PutPendingPing(ctx, store.PendingPing{
			Agent: a.Name, Subject: snap.Key(), EndState: state, Kind: end.Ping, Version: head, RunVersion: runHead, Detail: detail, CreatedAt: e.now(),
		})
		if err != nil {
			return err
		}
	}
	if end.Next != "" {
		return e.handoff(ctx, cfg, p, end.Next, snap.Key(), run, head)
	}
	return nil
}

func (e *Engine) endHolds(ctx context.Context, cfg *config.Config, a *agentfile.Agent, st *store.AgentSubject, snap core.Snapshot, end *agentfile.End) bool {
	if end.If.IsZero() {
		return true
	}
	cur := snap.CEL()
	return e.truth(ctx, a.Name+" ends if", &end.If, e.watchVars(ctx, cfg, cur, cur, snap.Scope(), st))
}

// handoff gives the subject to the next agent. When the run moved the head (a
// push), the next agent's own hold applies to the new head, so the review after a
// fixer's push waits for its CI; otherwise the next agent is queued now, and one
// active run per subject keeps the two serial.
func (e *Engine) handoff(ctx context.Context, cfg *config.Config, p pinned, name string, key core.SubjectKey, run *core.Run, head string) error {
	b := p.set.Agents[name]
	if b == nil || cfg.Agents[name] == nil {
		e.alert(ctx, "config", fmt.Sprintf("%s hands %s to %s, which is disabled or has no grant", agentOf(run), key, name), &key)
		return nil
	}
	shared, err := e.subject(ctx, key)
	if err != nil {
		return err
	}
	snap := e.forAgent(ctx, cfg, b, shared)
	if cur := snap.CEL(); !e.watched(b, cur) || !e.inGrant(ctx, cfg, name, key.Origin, cur) {
		return nil
	}
	st, err := e.d.Store.GetAgentSubject(ctx, name, key)
	if errors.Is(err, store.ErrNotFound) {
		st, err = &store.AgentSubject{Agent: name, Subject: key, FirstSeen: e.now(), Snapshot: snap}, nil
	}
	if err != nil {
		return err
	}
	marks, err := e.d.Store.GetMarks(ctx, name, key)
	if err != nil {
		return err
	}
	if b.Hold != nil && run != nil && head != run.Version {
		if st.HoldSince.IsZero() || st.HoldVersion != head {
			st.HoldSince, st.HoldVersion, st.HoldTrigger = e.now(), head, TriggerNext
		}
		marks.ActiveAt = e.now()
	} else if err := e.queue(ctx, cfg, p, b, st, &marks, snap, TriggerNext); err != nil {
		return err
	}
	st.UpdatedAt = e.now()
	if err := e.d.Store.PutAgentSubject(ctx, st); err != nil {
		return err
	}
	return e.d.Store.PutMarks(ctx, name, key, marks)
}

func agentOf(run *core.Run) string {
	if run == nil {
		return "an agent"
	}
	return run.Agent
}

// pushedHead is the version the run's last landed call that made one left (a
// push's commit), or "".
func (e *Engine) pushedHead(ctx context.Context, run *core.Run) (string, error) {
	if !run.Pushed {
		return "", nil
	}
	entries, err := e.d.Store.RunAudit(ctx, run.ID)
	if err != nil {
		return "", err
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if en := entries[i]; en.Outcome == core.AuditOK && en.Version != "" {
			return en.Version, nil
		}
	}
	return "", nil
}

// wrote reports whether the run made a successful write through api-proxy: any
// action of the vocabulary that is not a read, built-ins included.
func (e *Engine) wrote(ctx context.Context, cfg *config.Config, run *core.Run) (bool, error) {
	if run.Pushed {
		return true, nil
	}
	entries, err := e.d.Store.RunAudit(ctx, run.ID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(entries, func(en *core.AuditEntry) bool {
		a := cfg.Actions(en.Subject.Origin)[en.Action]
		return en.Outcome == core.AuditOK && a != nil && !a.IsRead()
	}), nil
}
