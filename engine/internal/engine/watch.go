package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/policy"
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
	for _, w := range watches(cfg, p.set) {
		if last, ok := e.lastWatch[w.key]; ok && now.Sub(last) < watchEvery(w.agents) {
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
func watches(cfg *config.Config, set *agentfile.Set) []watchGroup {
	byKey := map[watchKey][]*agentfile.Agent{}
	adapters := map[string]string{}
	for _, name := range sortedKeys(set.Agents) {
		a := set.Agents[name]
		if a.Source != nil && cfg.Agents[name] != nil {
			k := watchKey{a.Source.Connection, a.Source.Kind}
			byKey[k] = append(byKey[k], a)
			adapters[k.conn] = a.Source.Adapter
		}
	}
	var out []watchGroup
	for _, conn := range sortedKeys(adapters) {
		info, ok := adapter.Lookup(adapters[conn])
		if !ok {
			continue // agentfile only loads sources of registered adapters
		}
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
		e.alert(ctx, "config", err.Error(), nil)
		return
	}
	w := adapter.Watch{Kind: g.key.kind, ClosedWithin: closedWithin(g.agents), Agents: map[string]adapter.Grant{},
		Refresh: e.refresh[g.key], Last: map[core.SubjectKey]core.Snapshot{}}
	for _, a := range g.agents {
		w.Agents[a.Name] = cfg.AdapterGrant(a.Name, g.key.conn)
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
	for _, c := range changes {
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
}

// pollAlerts alerts each failure a Poll reported, by its alert kind, else by the
// connection's name.
func (e *Engine) pollAlerts(ctx context.Context, conn string, err error) {
	if err == nil {
		return
	}
	errs := []error{err}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		errs = j.Unwrap()
	}
	for _, err := range errs {
		kind := conn
		var a *adapter.Alert
		if errors.As(err, &a) {
			kind = a.Kind
		}
		e.alert(ctx, kind, err.Error(), nil)
	}
}

// evaluate is one agent's look at one subject: first sight, triggers, holds, and
// dormancy, queueing a run when one is due.
func (e *Engine) evaluate(ctx context.Context, cfg *config.Config, p pinned, a *agentfile.Agent, shared core.Snapshot) error {
	key := shared.Key()
	now := e.now()
	snap := e.forAgent(ctx, cfg, a, shared)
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
	inGrant := e.watched(a, cur) && e.inGrant(ctx, cfg, a.Name, key.Origin, cur)
	if first {
		st = &store.AgentSubject{Agent: a.Name, Subject: key, FirstSeen: now}
		marks.ActiveAt = now
		if inGrant && snap.Key().Kind == core.KindPR {
			st.LastVersion = e.lastMarkedHead(ctx, a.Name, key)
		}
	}
	var old map[string]any
	if st.Snapshot != nil {
		old = st.Snapshot.CEL()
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
		if !a.FirstSight.IsZero() && isOpen(cur) && e.truth(ctx, a.Name+" first_sight", &a.FirstSight, vars) {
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
		if entered := !(e.watched(a, old) && e.inGrant(ctx, cfg, a.Name, key.Origin, old)); entered && len(fired) == 0 && !a.FirstSight.IsZero() && isOpen(cur) {
			if snap.Key().Kind == core.KindPR && st.LastVersion == "" {
				st.LastVersion = e.lastMarkedHead(ctx, a.Name, key)
				vars = e.watchVars(ctx, cfg, old, cur, snap.Scope(), st)
			}
			if e.truth(ctx, a.Name+" first_sight", &a.FirstSight, vars) {
				fired = append(fired, agentfile.FirstSight)
			}
		}
		woke, err := e.woke(ctx, key, old, cur)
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
	if a.Hold == nil || !isOpen(snap.CEL()) {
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

// woke reports whether a person woke the subject between old and cur: a push that
// is not Jingles' own, an unmarked comment or review, or a review request. CI
// failures and conflicts alone do not, so a fix that keeps breaking CI stays
// capped.
func (e *Engine) woke(ctx context.Context, key core.SubjectKey, old, cur map[string]any) (bool, error) {
	for _, f := range []string{"activity_at", "last_requested_at"} {
		if timeField(cur, f).After(timeField(old, f)) {
			return true, nil
		}
	}
	head, _ := cur["version"].(string)
	if prev, _ := old["version"].(string); head == "" || head == prev {
		return false, nil
	}
	ours, err := e.d.Store.Produced(ctx, key, head)
	return !ours, err
}

// busy reports whether a run is queued or running on the subject.
func (e *Engine) busy(ctx context.Context, key core.SubjectKey) (bool, error) {
	runs, err := e.d.Store.SubjectRuns(ctx, key, "", 20)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(runs, func(r *core.Run) bool { return r.Status.Active() }), nil
}

// lastMarkedHead is the sha= of the agent's newest marked review on the PR: at
// first sight (a restart with an empty database, or the cutover) it stands in for
// last_version, so a head the agent already reviewed is not reviewed again.
func (e *Engine) lastMarkedHead(ctx context.Context, agent string, key core.SubjectKey) string {
	reviews, err := e.d.GitHub.MarkedReviews(ctx, key)
	if err != nil {
		e.d.Log.Warn("reading marked reviews at first sight", "subject", key, "err", err)
		return ""
	}
	for i := len(reviews) - 1; i >= 0; i-- {
		if m := reviews[i].Marker; m.Agent == agent && m.SHA != "" {
			return m.SHA
		}
	}
	return ""
}

// comment is the part of an issue comment hold.ack reads.
type comment struct {
	ID   int64 `json:"id"`
	User *struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
	Body      string    `json:"body"`
	CreatedAt time.Time `json:"created_at"`
}

// ack reacts once to each person's comment that matches hold.ack while the run is
// held, so its author knows it was seen. Not in manual mode, where every action
// waits for me; not to my own comments, bots', or Jingles' (marked); not to
// comments from before the agent first saw the subject or its last run.
func (e *Engine) ack(ctx context.Context, cfg *config.Config, a *agentfile.Agent, st *store.AgentSubject, marks *store.Marks, snap core.Snapshot) {
	if a.Hold.Ack == nil || cfg.PostingMode(snap.Key().Origin, author(snap)) != config.ModeAuto {
		return
	}
	key := snap.Key()
	since := later(st.FirstSeen, marks.AckedAt)
	if runs, err := e.d.Store.SubjectRuns(ctx, key, a.Name, 1); err == nil && len(runs) > 0 {
		since = later(since, runs[0].CreatedAt)
	}
	if !timeField(snap.CEL(), "activity_at").After(since) {
		return // nothing new from a person: no read needed
	}
	repo, number := ghRef(key)
	path := fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=100&since=%s", repo, number,
		url.QueryEscape(since.UTC().Format(time.RFC3339)))
	resp, err := e.d.GitHub.REST(ctx, core.RESTRequest{Token: core.TokenRead, Method: http.MethodGet, Path: path})
	if err != nil || resp.Status != http.StatusOK {
		e.d.Log.Warn("reading comments for hold.ack", "subject", key, "err", err)
		return
	}
	var comments []comment
	if err := json.Unmarshal(resp.Body, &comments); err != nil {
		return
	}
	for _, c := range comments {
		if c.User == nil || c.User.Type == "Bot" || cfg.IsMine(c.User.Login) || !c.CreatedAt.After(since) {
			continue
		}
		if _, marked := policy.TrailingMarker(c.Body); marked || !a.Hold.Ack.Match.MatchString(c.Body) {
			continue
		}
		body, _ := json.Marshal(map[string]string{"content": a.Hold.Ack.Reaction})
		resp, err := e.d.GitHub.REST(ctx, core.RESTRequest{Token: core.TokenWrite, Method: http.MethodPost, Body: body,
			Path: fmt.Sprintf("/repos/%s/issues/comments/%d/reactions", repo, c.ID)})
		if err != nil || resp.Status/100 != 2 {
			e.d.Log.Warn("hold.ack reaction", "subject", key, "comment", c.ID, "err", err)
			continue
		}
		marks.AckedAt = later(marks.AckedAt, c.CreatedAt)
	}
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
