package engine

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/policy"
	"github.com/jgchn/jingles/adapterkit/yamlutil"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/store"
)

// DefaultStaleAfter is the dormancy time when review.stale_after is unset.
const DefaultStaleAfter = 48 * time.Hour

// errGate is a gate that could not answer: the subject's baseline stays, so the
// change is evaluated again on the next look.
var errGate = errors.New("gate did not answer")

// watch runs each watch that is due: one per connection and kind, polled at the
// shortest every: of the agents on it. Agents watching one kind share its Poll,
// so all of them are evaluated whenever it runs: a listing reports each change
// once.
func (e *Engine) watch(ctx context.Context, cfg *config.Config, p pinned) {
	now := e.now()
	for _, w := range e.watches(cfg, p.set) {
		if last, ok := e.lastWatch[w.key]; ok && now.Sub(last) < watchEvery(w.agents) {
			continue
		}
		// A connection that is not ready waits; its next look catches up.
		if !e.ready[w.key.conn] {
			continue
		}
		e.lastWatch[w.key] = now
		e.watchOne(ctx, cfg, p, w)
	}
}

// watchKey names one watch: a connection and a kind of its source.
type watchKey struct {
	conn string
	kind core.SubjectKind
}

type watchGroup struct {
	key    watchKey
	agents []*agentfile.Agent
}

// watches are the set's watches: its agents with a source and a grant, by
// connection and then kind, in the order the adapter publishes its kinds.
func (e *Engine) watches(cfg *config.Config, set *agentfile.Set) []watchGroup {
	byKey := map[watchKey][]*agentfile.Agent{}
	adapters := map[string]string{}
	for _, name := range sortedKeys(set.Agents) {
		a := set.Agents[name]
		if a.Source == nil || cfg.Agents[name] == nil {
			continue
		}
		for _, conn := range cfg.SourceConnections(name, a.Source.Connection) {
			k := watchKey{conn, a.Source.Kind}
			byKey[k] = append(byKey[k], a)
			adapters[conn] = a.Source.Adapter
		}
	}
	var out []watchGroup
	for _, conn := range sortedKeys(adapters) {
		// Agent files load only sources of adapters that reported.
		info, _ := e.d.Registry.Info(adapters[conn])
		for _, ks := range info.Kinds {
			if k := (watchKey{conn, ks.Kind}); len(byKey[k]) > 0 {
				out = append(out, watchGroup{k, byKey[k]})
			}
		}
	}
	return out
}

// watchEvery is how often a watch runs: the shortest every: of its agents.
func watchEvery(agents []*agentfile.Agent) time.Duration {
	every := agents[0].Source.Every
	for _, a := range agents {
		every = min(every, a.Source.Every)
	}
	return every
}

// watchOne polls one watch and evaluates its agents on each subject it reports.
// What the core fails to store or evaluate is looked at again next time.
func (e *Engine) watchOne(ctx context.Context, cfg *config.Config, p pinned, g watchGroup) {
	src, err := e.d.Sources.Source(ctx, g.key.conn)
	if err != nil {
		e.adapterAlerts(ctx, g.key.conn, nil, err)
		return
	}
	w := adapter.Watch{Kind: g.key.kind, ClosedWithin: closedWithin(g.agents), Agents: map[string]adapter.Grant{},
		Refresh: e.refresh[g.key], Last: map[core.SubjectKey]core.Snapshot{}, Options: map[string]any{}, Now: e.now()}
	for _, a := range g.agents {
		w.Agents[a.Name] = cfg.AdapterGrant(a.Name, g.key.conn)
		if a.Source.Options != nil {
			w.Options[a.Name] = a.Source.Options
		}
		held, err := e.d.Store.HeldSubjects(ctx, a.Name)
		if err != nil {
			e.d.Log.Error("reading held subjects", "agent", a.Name, "err", err)
			return
		}
		for _, k := range held {
			if k.Origin == g.key.conn && k.Kind == g.key.kind && !slices.Contains(w.Refresh, k) {
				w.Refresh = append(w.Refresh, k)
			}
		}
	}
	stored, err := e.d.Store.OpenSnapshots(ctx, g.key.conn, g.key.kind)
	if err != nil {
		e.d.Log.Error("reading open snapshots", "connection", g.key.conn, "err", err)
		return
	}
	for _, s := range stored {
		w.Last[s.Key()] = s
	}
	w.Unfinished = func(k core.SubjectKey) bool { return e.unfinished(ctx, k) }
	w.Listed = func(scope string, agents []string) {
		for _, a := range agents {
			e.watchedSince(ctx, a, g.key.conn, scope) // recorded at the first listing, before any subject
		}
	}
	changes, err := src.Poll(ctx, w)
	delete(e.refresh, g.key)
	e.pollAlerts(ctx, g.key.conn, err)
	again := func(k core.SubjectKey) {
		if !slices.Contains(e.refresh[g.key], k) {
			e.refresh[g.key] = append(e.refresh[g.key], k)
		}
	}
	changed := map[core.SubjectKey]bool{}
	for _, c := range changes {
		changed[c.Key] = true
		if err := e.d.Store.PutSubject(ctx, c.New, e.now()); err != nil {
			again(c.Key)
			e.d.Log.Error("storing a snapshot", "subject", c.Key, "err", err)
			continue
		}
		for _, a := range g.agents {
			if !slices.Contains(c.Agents, a.Name) {
				continue
			}
			if err := e.evaluate(ctx, cfg, p, a, c.New); err != nil {
				again(c.Key)
				if !errors.Is(err, errGate) {
					e.d.Log.Error("evaluating", "agent", a.Name, "subject", c.Key, "err", err)
				}
			}
		}
	}
	// A timed trigger can come due on a subject that did not change.
	for k, snap := range w.Last {
		if changed[k] {
			continue
		}
		for _, a := range g.agents {
			if !e.due(ctx, cfg, a, snap) {
				continue
			}
			if err := e.evaluate(ctx, cfg, p, a, snap); err != nil && !errors.Is(err, errGate) {
				e.d.Log.Error("evaluating", "agent", a.Name, "subject", k, "err", err)
			}
		}
	}
}

// due reports whether one of a's timed triggers (those that read last_run_at)
// holds on a subject the agent has seen, as it was last polled.
func (e *Engine) due(ctx context.Context, cfg *config.Config, a *agentfile.Agent, shared core.Snapshot) bool {
	var timed []*yamlutil.Item[policy.Expr]
	for i := range a.Triggers {
		if a.Triggers[i].Value.Program().Uses(policy.VarLastRunAt) {
			timed = append(timed, &a.Triggers[i])
		}
	}
	if len(timed) == 0 {
		return false
	}
	st, err := e.d.Store.GetAgentSubject(ctx, a.Name, shared.Key())
	if err != nil || st.Snapshot == nil {
		return false
	}
	snap := e.forAgent(ctx, a, shared)
	cur := snap.CEL()
	if !e.watched(a, snap) || !e.inGrant(ctx, cfg, a.Name, shared.Key().Origin, cur) {
		return false
	}
	vars := e.watchVars(ctx, cfg, st.Snapshot.CEL(), cur, snap.Scope(), st)
	for _, t := range timed {
		if e.truth(ctx, a.Name+" triggers."+t.Name, &t.Value, vars) {
			return true
		}
	}
	return false
}

// pollAlerts alerts each failure a Poll reported, by its alert kind, else by the
// connection's name.
func (e *Engine) pollAlerts(ctx context.Context, conn string, err error) {
	e.adapterAlerts(ctx, conn, nil, err)
}

// adapterAlerts alerts each failure an adapter reported, on key when it is about
// one subject.
func (e *Engine) adapterAlerts(ctx context.Context, conn string, key *core.SubjectKey, err error) {
	if err == nil {
		return
	}
	errs := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		errs = j.Unwrap()
	}
	for _, err := range errs {
		if engadapter.Unavailable(err) {
			// The outage is alerted once where it is found (discover).
			e.d.Log.Warn("adapter unavailable", "connection", conn, "err", err)
			continue
		}
		kind := conn
		var a *adapter.Alert
		if errors.As(err, &a) {
			kind = a.Kind
		}
		e.alert(ctx, kind, err.Error(), key)
	}
}

// evaluate is one agent's look at one subject: first sight, triggers, holds, and
// dormancy, queueing a run when one is due.
func (e *Engine) evaluate(ctx context.Context, cfg *config.Config, p pinned, a *agentfile.Agent, shared core.Snapshot) error {
	key := shared.Key()
	now := e.now()
	snap := e.forAgent(ctx, a, shared)
	cur := snap.CEL()
	st, err := e.d.Store.GetAgentSubject(ctx, a.Name, key)
	first := errors.Is(err, store.ErrNotFound)
	if err != nil && !first {
		return err
	}
	marks, err := e.d.Store.GetMarks(ctx, a.Name, key)
	if err != nil {
		return err
	}
	inGrant := e.watched(a, snap) && e.inGrant(ctx, cfg, a.Name, key.Origin, cur)
	if first {
		st = &store.AgentSubject{Agent: a.Name, Subject: key, FirstSeen: now}
		marks.ActiveAt = now
		if inGrant {
			st.LastVersion = e.lastActed(ctx, a.Name, key)
		}
	}
	prev := st.Snapshot
	var old map[string]any
	if prev != nil {
		old = prev.CEL()
	}
	save := func() error {
		st.Snapshot, st.UpdatedAt = snap, now
		if err := e.d.Store.PutAgentSubject(ctx, st); err != nil {
			return err
		}
		return e.d.Store.PutMarks(ctx, a.Name, key, marks)
	}
	if !inGrant {
		// Closed (and not watched closed), or not this agent's: the baseline moves
		// on, so a request that arrives later is a change, and nothing stays held.
		dropHold(st)
		return save()
	}

	vars := e.watchVars(ctx, cfg, old, cur, snap.Scope(), st)
	var fired []string
	if old == nil {
		// A subject first seen closed gets its baseline only: it closed before
		// the agent knew it.
		if !a.FirstSight.IsZero() && snap.Open() && e.truth(ctx, a.Name+" first_sight", &a.FirstSight, vars) {
			fired = append(fired, agentfile.FirstSight)
		}
	} else {
		for i := range a.Triggers {
			t := &a.Triggers[i]
			if e.truth(ctx, a.Name+" triggers."+t.Name, &t.Value, vars) {
				fired = append(fired, t.Name)
			}
		}
		// A subject that just entered the grant (an issue losing a skipped label, a
		// PR that comes into scope) gets the first sight it never had inside it,
		// unless a transition trigger already says why it entered.
		if entered := !(e.watched(a, prev) && e.inGrant(ctx, cfg, a.Name, key.Origin, old)); entered && len(fired) == 0 && !a.FirstSight.IsZero() && snap.Open() {
			if st.LastVersion == "" {
				st.LastVersion = e.lastActed(ctx, a.Name, key)
				vars = e.watchVars(ctx, cfg, old, cur, snap.Scope(), st)
			}
			if e.truth(ctx, a.Name+" first_sight", &a.FirstSight, vars) {
				fired = append(fired, agentfile.FirstSight)
			}
		}
		woke, err := e.woke(ctx, key, prev, snap)
		if err != nil {
			return err
		}
		if woke {
			st.Rounds = 0 // a person woke the subject: a fresh set of rounds
		}
	}
	if len(fired) > 0 {
		st.Dormant = false
		marks.ActiveAt = now
	}
	if len(fired) > 0 {
		if t := heldTrigger(a, fired); t != "" {
			if st.HoldSince.IsZero() || st.HoldVersion != snap.Version() {
				st.HoldSince, st.HoldVersion, st.HoldTrigger = now, snap.Version(), t
			}
		} else if err := e.queue(ctx, cfg, p, a, st, &marks, snap, fired[0]); err != nil {
			return err
		}
	}
	if !st.HoldSince.IsZero() {
		if err := e.held(ctx, cfg, p, a, st, &marks, snap); err != nil {
			return err
		}
	}
	return save()
}

// heldTrigger is the first fired trigger that hold.for lists, or "" when the hold
// does not apply. One held trigger holds the run even when others fired with it
// (a push with a comment waits for CI, as today); triggers alone outside hold.for
// skip the hold.
func heldTrigger(a *agentfile.Agent, fired []string) string {
	if a.Hold == nil {
		return ""
	}
	for _, t := range fired {
		if slices.Contains(a.Hold.For, t) {
			return t
		}
	}
	return ""
}

func dropHold(st *store.AgentSubject) {
	st.HoldSince, st.HoldVersion, st.HoldTrigger = time.Time{}, "", ""
}

// held re-checks a hold: a new head restarts it, an open hold.until with no run
// active on the subject releases it into a run, and a hold on a head with no
// activity for stale_after goes dormant. While it waits and is not dormant,
// hold.ack acknowledges comments.
func (e *Engine) held(ctx context.Context, cfg *config.Config, p pinned, a *agentfile.Agent, st *store.AgentSubject, marks *store.Marks, snap core.Snapshot) error {
	now := e.now()
	// The agent file changed under the hold, or the subject closed: a hold waits
	// on an open subject only, even for a watch that sees closed ones.
	if a.Hold == nil || !snap.Open() {
		dropHold(st)
		return nil
	}
	if st.HoldVersion != snap.Version() {
		st.HoldSince, st.HoldVersion = now, snap.Version()
	}
	busy, err := e.busy(ctx, snap.Key())
	if err != nil {
		return err
	}
	var old map[string]any
	if st.Snapshot != nil {
		old = st.Snapshot.CEL()
	}
	vars := e.watchVars(ctx, cfg, old, snap.CEL(), snap.Scope(), st)
	open := e.truth(ctx, a.Name+" hold.until", &a.Hold.Until, vars)
	switch {
	case busy:
		// One active run per subject: the hold waits for it.
	case open:
		trigger := st.HoldTrigger
		dropHold(st)
		st.Dormant = false
		return e.queue(ctx, cfg, p, a, st, marks, snap, trigger)
	case !st.Dormant:
		e.ack(ctx, cfg, a, st, marks, snap)
	}
	stale := time.Duration(cfg.Limits.StaleAfter)
	if stale <= 0 {
		stale = DefaultStaleAfter
	}
	// A hold on a head with no activity for stale_after goes dormant, as today's
	// sweep: it stops acknowledging comments, but keeps its hold, so green CI still
	// releases it. A hold on a subject without a head waits on time or people, such
	// as an ask's timeout, which its until: bounds.
	if !busy && snap.Version() != "" && now.Sub(marks.ActiveAt) >= stale {
		st.Dormant = true
	}
	return nil
}

// woke reports whether a person woke the subject between old and cur: newer
// activity as its source counts it (such as an unmarked comment or review), or
// a new version that is not Jingles' own push. CI failures
// and conflicts alone do not, so a fix that keeps breaking CI stays capped.
func (e *Engine) woke(ctx context.Context, key core.SubjectKey, old, cur core.Snapshot) (bool, error) {
	if cur.ActivityAt().After(old.ActivityAt()) {
		return true, nil
	}
	head := cur.Version()
	if head == "" || head == old.Version() {
		return false, nil
	}
	ours, err := e.d.Store.Produced(ctx, key, head)
	return !ours, err
}

// unfinished reports whether the subject's newest run is not final: queued,
// running, or failed with a retry to come. An error says yes, so a slot is not
// closed under a run.
func (e *Engine) unfinished(ctx context.Context, key core.SubjectKey) bool {
	runs, err := e.d.Store.SubjectRuns(ctx, key, "", 1)
	if err != nil {
		return true
	}
	if len(runs) == 0 {
		return false
	}
	r := runs[0]
	if r.Status.Active() {
		return true
	}
	if r.Status != core.RunFailed || e.now().Sub(r.EndedAt) > retryWindow {
		return false
	}
	n, err := e.failedInARow(ctx, r)
	if err != nil {
		return true
	}
	_, set := e.d.Agents.Current()
	var a *agentfile.Agent
	if set != nil {
		a = set.Agents[r.Agent]
	}
	_, retries := retryIn(n, isScript(a))
	return retries
}

// busy reports whether a run is queued or running on the subject.
func (e *Engine) busy(ctx context.Context, key core.SubjectKey) (bool, error) {
	runs, err := e.d.Store.SubjectRuns(ctx, key, "", 20)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(runs, func(r *core.Run) bool { return r.Status.Active() }), nil
}

// lastActed is the version the agent last acted on as the subject's source tells
// it, when the source can: at first sight it stands in for last_version, so a
// version the agent already handled before the database knew it is not handled
// again.
func (e *Engine) lastActed(ctx context.Context, agent string, key core.SubjectKey) string {
	h, err := e.d.Sources.Handle(ctx, key.Origin)
	if err != nil {
		return ""
	}
	b, ok := adapter.As[adapter.Baseliner](h)
	if !ok {
		return ""
	}
	v, err := b.LastActed(ctx, agent, key)
	if err != nil {
		e.d.Log.Warn("reading what the agent last acted on at first sight", "subject", key, "err", err)
	}
	return v
}

// ack acknowledges each person's message that matches hold.ack while the run is
// held, so its author knows it was seen. Not to messages from before the agent
// first saw the subject or its last run. The subject's source decides who counts
// as a person, and whether its writes wait for me (a manual mode).
func (e *Engine) ack(ctx context.Context, cfg *config.Config, a *agentfile.Agent, st *store.AgentSubject, marks *store.Marks, snap core.Snapshot) {
	if a.Hold.Ack == nil {
		return
	}
	key := snap.Key()
	since := later(st.FirstSeen, marks.AckedAt)
	if runs, err := e.d.Store.SubjectRuns(ctx, key, a.Name, 1); err == nil && len(runs) > 0 {
		since = later(since, runs[0].CreatedAt)
	}
	if !snap.ActivityAt().After(since) {
		return // nothing new from a person: no read needed
	}
	h, err := e.d.Sources.Handle(ctx, key.Origin)
	if err != nil {
		return
	}
	ack, ok := adapter.As[adapter.Acknowledger](h)
	if !ok {
		return
	}
	acked, err := ack.Acknowledge(ctx, snap, since, a.Hold.Ack.Match, a.Hold.Ack.Reaction)
	if err != nil {
		e.d.Log.Warn("hold.ack", "subject", key, "err", err)
	}
	marks.AckedAt = later(marks.AckedAt, acked)
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
