package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/store"
)

// Ping kinds with a meaning of their own; any other kind an agent file names is
// sent as is.
const (
	PingReady    = "ready"
	PingBlocked  = "blocked"
	PingRejected = "rejected"
)

// flushPings sends the pending pings that are due: never in quiet hours (they wait
// for the end), once per kind and version, only while the version they are about
// is still the subject's (a run's push waits for the watch to see it), and once
// their end's until: holds. While the sink's connection is unavailable they wait
// for it too; a sink that answers with a failure drops the ping. Pings are not
// engine alerts: no hourly limit applies.
func (e *Engine) flushPings(ctx context.Context, cfg *config.Config) {
	if e.d.Pings == nil || cfg.InQuietHours(e.now()) {
		return
	}
	pending, err := e.d.Store.PendingPings(ctx)
	if err != nil {
		e.d.Log.Error("listing pending pings", "err", err)
		return
	}
	for _, p := range pending {
		if err := e.flushPing(ctx, cfg, p); err != nil {
			e.d.Log.Error("sending a ping", "kind", p.Kind, "subject", p.Subject, "err", err)
		}
	}
}

func (e *Engine) flushPing(ctx context.Context, cfg *config.Config, p store.PendingPing) error {
	shared, err := e.subject(ctx, p.Subject)
	if errors.Is(err, errNoSnapshot) {
		return e.d.Store.DeletePendingPing(ctx, p.Agent, p.Subject)
	}
	if err != nil {
		return err
	}
	if isOpen(shared.CEL()) && p.RunVersion != "" && shared.Version() == p.RunVersion {
		return nil // the run pushed p.Version, which the watch has not seen yet
	}
	if !isOpen(shared.CEL()) || shared.Version() != p.Version {
		// Closed, or moved on: the ping is about a state that is gone.
		return e.d.Store.DeletePendingPing(ctx, p.Agent, p.Subject)
	}
	if ok, err := e.pingDue(ctx, cfg, p, shared); !ok || err != nil {
		return err
	}
	first, err := e.d.Store.RecordPing(ctx, p.Kind, p.Subject, p.Version, e.now())
	if err != nil {
		return err
	}
	if !first {
		return e.d.Store.DeletePendingPing(ctx, p.Agent, p.Subject)
	}
	key := p.Subject
	err = e.d.Pings.Send(ctx, core.Alert{
		Kind: p.Kind, Subject: &key, Text: pingText(cfg, p, shared), URL: shared.URL(),
	})
	if engadapter.Unavailable(err) {
		// The sink's connection is down or not up yet (its outage is alerted on
		// its own): the ping stays pending and goes out once it is back.
		return e.d.Store.ForgetPing(ctx, p.Kind, p.Subject, p.Version)
	}
	return errors.Join(err, e.d.Store.DeletePendingPing(ctx, p.Agent, p.Subject))
}

// pingDue reports whether the until: of the end that asked for p holds on the
// subject as the agent sees it now. An end without one, or an agent or end the
// current set no longer has, sends at once.
func (e *Engine) pingDue(ctx context.Context, cfg *config.Config, p store.PendingPing, shared core.Snapshot) (bool, error) {
	_, set := e.d.Agents.Current()
	if set == nil || set.Agents[p.Agent] == nil {
		return true, nil
	}
	a := set.Agents[p.Agent]
	end := a.Ends[p.EndState]
	if end == nil || end.Ping != p.Kind {
		end = nil
		for _, state := range a.EndStates() { // a ping pending from before end_state was kept
			if a.Ends[state].Ping == p.Kind {
				end = a.Ends[state]
				break
			}
		}
	}
	if end == nil || end.Until.IsZero() {
		return true, nil
	}
	st, err := e.d.Store.GetAgentSubject(ctx, a.Name, p.Subject)
	if errors.Is(err, store.ErrNotFound) {
		st, err = &store.AgentSubject{Agent: a.Name, Subject: p.Subject}, nil
	}
	if err != nil {
		return false, err
	}
	cur := e.forAgent(ctx, cfg, a, shared).CEL()
	return e.truth(ctx, a.Name+" ends until", &end.Until, e.watchVars(ctx, cfg, cur, cur, shared.Scope(), st)), nil
}

// pingText is the message: today's words for the engine's own kinds, and for any
// other kind (a script agent's, say) one built from the kind, the agent, the
// subject and its author, and the end's detail, which says what happened. The
// sink adds the subject's URL.
func pingText(cfg *config.Config, p store.PendingPing, snap core.Snapshot) string {
	what := snap.Label()
	detail := ""
	if p.Detail != "" {
		detail = ": " + p.Detail
	}
	switch p.Kind {
	case PingReady:
		return ":white_check_mark: Ready to merge: " + what
	case PingBlocked:
		return fmt.Sprintf(":warning: %s blocked on %s%s.", p.Agent, what, detail)
	case PingRejected:
		return fmt.Sprintf(":x: %s recommends rejecting %s%s.", p.Agent, what, detail)
	}
	if a := author(snap); a != "" && !strings.EqualFold(a, cfg.Owner) {
		what += " (@" + a + ")"
	}
	return fmt.Sprintf(":bell: %s (%s) on %s%s", p.Kind, p.Agent, what, detail)
}

// grants reports whether the agent's grant on conn lists action under act:.
func grants(cfg *config.Config, agent, conn, action string) bool {
	g := cfg.Grant(agent, conn)
	return g != nil && g.ActEntry(action) != nil
}
