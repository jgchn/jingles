package engine

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/policy"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/store"
)

// ignoreChecks is the agent's source.ignore_checks list from config. A key that is
// not a list is reported and ignores nothing, so CI never reads greener than it is.
func (e *Engine) ignoreChecks(ctx context.Context, cfg *config.Config, a *agentfile.Agent) []string {
	if a.Source == nil || a.Source.IgnoreChecks == "" {
		return nil
	}
	l, err := cfg.StringList(a.Source.Connection, a.Source.IgnoreChecks)
	if err != nil {
		e.alert(ctx, "config", fmt.Sprintf("%s: source.ignore_checks: %v", a.Name, err), nil)
		return nil
	}
	return l
}

// forAgent is the shared snapshot as one agent sees it: its source's view with
// the agent's source options (GitHub leaves its ignore_checks out of CI).
func (e *Engine) forAgent(ctx context.Context, cfg *config.Config, a *agentfile.Agent, snap core.Snapshot) core.Snapshot {
	ignore := e.ignoreChecks(ctx, cfg, a)
	if len(ignore) == 0 {
		return snap
	}
	src, err := e.d.Sources.Source(ctx, snap.Key().Origin)
	if err != nil {
		e.alert(ctx, "config", err.Error(), nil)
		return snap
	}
	if v, ok := adapter.As[adapter.Viewer](src); ok {
		return v.View(snap, map[string]any{"ignore_checks": ignore})
	}
	return snap
}

// inGrant reports whether the agent's grant on conn, the subject's connection,
// covers the subject: its subjects: predicate holds (or it has none). An error is
// a no. A built-in source (the schedule) has no grant entry: the agent's grant
// covers its own subjects there.
func (e *Engine) inGrant(ctx context.Context, cfg *config.Config, agent, conn string, subject map[string]any) bool {
	if engadapter.Builtin(conn) {
		return cfg.Agents[agent] != nil
	}
	g := cfg.Grant(agent, conn)
	if g == nil {
		return false
	}
	if g.Subjects.IsZero() {
		return true
	}
	ok, err := g.Subjects.Bool(ctx, map[string]any{
		policy.VarSubject: subject, policy.VarMe: cfg.Owner, policy.VarConfig: cfg.Values(conn),
	})
	if err != nil {
		e.d.Log.Warn("grant subjects", "agent", agent, "err", err)
	}
	return ok
}

// watchVars are the CEL variables of triggers, first_sight, hold.until, and ends'
// if:. old is nil at first sight.
func (e *Engine) watchVars(ctx context.Context, cfg *config.Config, old, cur map[string]any, scope string, st *store.AgentSubject) map[string]any {
	now := e.now()
	var heldFor time.Duration
	if !st.HoldSince.IsZero() {
		heldFor = now.Sub(st.HoldSince)
	}
	var o any
	if old != nil {
		o = old
	}
	return map[string]any{
		policy.VarOld: o, policy.VarNew: cur, policy.VarSubject: cur,
		policy.VarMe: cfg.Owner, policy.VarConfig: cfg.Values(st.Subject.Origin),
		policy.VarLastVersion: st.LastVersion, policy.VarHeldFor: heldFor,
		policy.VarLastEnd: e.lastEnd(ctx, st), policy.VarNow: now.UTC(),
		policy.VarEnds:         e.ends(ctx, st.Subject),
		policy.VarWatchedSince: e.watchedSince(ctx, st.Agent, st.Subject.Origin, scope).UTC(),
	}
}

// watchedSince is when the agent first watched scope (Snapshot.Scope) of origin,
// kept in the store across restarts; now when the store cannot say.
func (e *Engine) watchedSince(ctx context.Context, agent, origin, scope string) time.Time {
	scope = origin + "/" + scope
	k := agent + " " + scope
	if t, ok := e.watchedAt[k]; ok {
		return t
	}
	t, err := e.d.Store.WatchedSince(ctx, agent, scope, e.now())
	if err != nil {
		e.d.Log.Warn("reading when an agent first watched a scope", "agent", agent, "scope", scope, "err", err)
		return e.now()
	}
	e.watchedAt[k] = t
	return t
}

// ends is each agent's newest successful run on the subject, as {end, version}.
func (e *Engine) ends(ctx context.Context, key core.SubjectKey) map[string]any {
	out := map[string]any{}
	runs, err := e.d.Store.SubjectRuns(ctx, key, "", 50)
	if err != nil {
		e.d.Log.Warn("reading runs for ends", "subject", key, "err", err)
		return out
	}
	for _, r := range runs {
		if _, seen := out[r.Agent]; !seen && r.Status == core.RunSucceeded {
			out[r.Agent] = map[string]any{"end": r.EndState, "version": r.Version}
		}
	}
	return out
}

// lastEnd is the end state of the agent's newest successful run on the subject,
// or "". A stuck end the engine applied without a run is not one.
func (e *Engine) lastEnd(ctx context.Context, st *store.AgentSubject) string {
	runs, err := e.d.Store.SubjectRuns(ctx, st.Subject, st.Agent, 20)
	if err != nil {
		e.d.Log.Warn("reading runs for last_end", "agent", st.Agent, "subject", st.Subject, "err", err)
		return ""
	}
	for _, r := range runs {
		if r.Status == core.RunSucceeded {
			return r.EndState
		}
	}
	return ""
}

// truth evaluates a predicate; an error is false and logged, since a broken
// expression must neither run an agent nor stop the others.
func (e *Engine) truth(ctx context.Context, what string, x *policy.Expr, vars map[string]any) bool {
	ok, err := x.Bool(ctx, vars)
	if err != nil {
		e.d.Log.Warn("CEL", "where", what, "err", err)
	}
	return ok
}

func isOpen(cur map[string]any) bool { return cur["state"] == "open" }

// watched reports whether the agent may run on the subject as it is now: open,
// or closed within its source's closed_within.
func (e *Engine) watched(a *agentfile.Agent, cur map[string]any) bool {
	if isOpen(cur) {
		return true
	}
	if a.Source == nil || a.Source.ClosedWithin == 0 {
		return false
	}
	closed := timeField(cur, "closed_at")
	return !closed.IsZero() && e.now().Sub(closed) <= a.Source.ClosedWithin
}

// closedWithin is the longest closed_within of agents: 0 when none watches
// closed subjects.
func closedWithin(agents []*agentfile.Agent) time.Duration {
	var d time.Duration
	for _, a := range agents {
		d = max(d, a.Source.ClosedWithin)
	}
	return d
}

func author(snap core.Snapshot) string {
	s, _ := snap.CEL()["author"].(string)
	return s
}

func timeField(m map[string]any, k string) time.Time {
	t, _ := m[k].(time.Time)
	return t
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
