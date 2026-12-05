package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/policy"
	"github.com/jgchn/jingles/engine/internal/store"
)

// Ping kinds with a meaning of their own; any other kind an agent file names is
// sent as is.
const (
	// PingReady waits until the subject is green and mergeable, whichever comes
	// last after the end state, as today's ready ping does.
	PingReady    = "ready"
	PingBlocked  = "blocked"
	PingRejected = "rejected"
)

// flushPings sends the pending pings that are due: never in quiet hours (they wait
// for the end), once per kind and head, and only while the head they are about is
// still the subject's (a run's push waits for the watch to see it). Pings are not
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
	if isOpen(shared.CEL()) && p.RunHead != "" && shared.Head() == p.RunHead {
		return nil // the run pushed p.Head, which the watch has not seen yet
	}
	if !isOpen(shared.CEL()) || shared.Head() != p.Head {
		// Closed, or moved on: the ping is about a state that is gone.
		return e.d.Store.DeletePendingPing(ctx, p.Agent, p.Subject)
	}
	if p.Kind == PingReady && isDraft(shared) {
		// A draft is not ready to merge; the implementer's draft gets pr-handoff's
		// ping instead, as today.
		return e.d.Store.DeletePendingPing(ctx, p.Agent, p.Subject)
	}
	if p.Kind == PingReady && !e.ready(ctx, cfg, p.Agent, shared) {
		return nil
	}
	first, err := e.d.Store.RecordPing(ctx, p.Kind, p.Subject, p.Head, e.now())
	if err != nil {
		return err
	}
	if err := e.d.Store.DeletePendingPing(ctx, p.Agent, p.Subject); err != nil {
		return err
	}
	if !first {
		return nil
	}
	key := p.Subject
	return e.d.Pings.Send(ctx, core.Alert{
		Kind: p.Kind, Subject: &key, Text: pingText(cfg, p, shared), URL: subjectURL(key, shared.Kind()),
	})
}

func isDraft(snap core.Snapshot) bool {
	pr, ok := snap.(*core.PR)
	return ok && pr.Draft
}

// ready is the ready ping's rule: CI green or absent (with the agent's
// ignore_checks) and GitHub reporting no conflict. A mergeable GitHub is still
// computing keeps the ping waiting.
func (e *Engine) ready(ctx context.Context, cfg *config.Config, agent string, shared core.Snapshot) bool {
	pr, ok := shared.(*core.PR)
	if !ok {
		return true
	}
	snap := shared
	if _, set := e.d.Agents.Current(); set != nil && set.Agents[agent] != nil {
		snap = e.forAgent(ctx, cfg, set.Agents[agent], shared)
	}
	ci := snap.(*core.PR).CI.State
	return (ci == core.CISuccess || ci == core.CINone || ci == "") && pr.Mergeable == "MERGEABLE"
}

// pingText is the message: today's words for the engine's own kinds, and for any
// other kind (a script agent's, say) one built from the kind, the agent, the
// subject and its author, and the end's detail, which says what happened. The
// sink adds the subject's URL.
func pingText(cfg *config.Config, p store.PendingPing, snap core.Snapshot) string {
	what := label(snap)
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
	if a := author(snap); a != "" && !cfg.IsMine(a) {
		what += " (@" + a + ")"
	}
	return fmt.Sprintf(":bell: %s (%s) on %s%s", p.Kind, p.Agent, what, detail)
}

// ReadyState is the end state that says a subject is ready; any other end of a
// run that may dismiss approvals takes back Jingles' approvals of older heads.
const ReadyState = "READY"

// DismissAction is the grant entry that marks a run whose non-ready end
// dismisses stale approvals: the hook is keyed on the grant, not the agent.
const DismissAction = "pr.review.dismiss"

// dismissStale is the stale-approval hook: when a run whose grant includes
// pr.review.dismiss ends in a state other than READY, Jingles' own approvals of
// older heads are dismissed, since they still count toward branch protection.
// Each dismissal goes through the audit log with the run's marker, as every
// write does; in manual mode it is skipped like every other action.
func (e *Engine) dismissStale(ctx context.Context, cfg *config.Config, a *agentfile.Agent, r *core.Run, state string, snap core.Snapshot) {
	if r.Kind != core.KindPR || state == ReadyState || !grants(cfg, a.Name, DismissAction) {
		return
	}
	if !isOpen(snap.CEL()) || cfg.PostingMode(author(snap)) != config.ModeAuto {
		return
	}
	key := r.Subject
	reviews, err := e.d.GitHub.MarkedReviews(ctx, key)
	if err != nil {
		e.githubAlert(ctx, "Reading Jingles' approvals of "+key.String(), err)
		return
	}
	link := e.reviewLink(ctx, r)
	for _, rv := range reviews {
		if rv.State != "APPROVED" || rv.CommitID == r.HeadSHA {
			continue
		}
		path := fmt.Sprintf("/repos/%s/pulls/%d/reviews/%d/dismissals", key.Repo, key.Number, rv.ID)
		entry := &core.AuditEntry{
			RunID: r.ID, At: e.now(), Agent: r.Agent, Subject: key, Action: DismissAction,
			Method: http.MethodPut, Path: core.ProxyGitHubPrefix + path, Outcome: core.AuditPending,
			Summary: fmt.Sprintf("%s: dismiss approval %d of %s (engine hook)", DismissAction, rv.ID, short(rv.CommitID)),
		}
		if err := e.d.Store.AppendAudit(ctx, entry); err != nil {
			e.d.Log.Error("auditing a dismissal", "run", r.ID, "err", err)
			return
		}
		m := policy.Marker{Agent: r.Agent, Run: r.ID, Call: entry.Seq, SHA: r.HeadSHA}
		msg := policy.WithMarker(fmt.Sprintf("A newer commit (%s) isn't ready to merge yet%s", short(r.HeadSHA), link), m)
		body, _ := json.Marshal(map[string]string{"message": msg, "event": "DISMISS"})
		resp, err := e.d.GitHub.REST(ctx, core.RESTRequest{Token: core.TokenWrite, Method: http.MethodPut, Path: path, Body: body})
		entry.Body, entry.Marker, entry.Outcome = msg, m.String(), core.AuditOK
		switch {
		case err != nil:
			entry.Outcome, entry.Reason = core.AuditUnknown, err.Error()
		case resp.Status/100 != 2:
			entry.Outcome, entry.Status, entry.Reason = core.AuditFailed, resp.Status, fmt.Sprintf("GitHub answered %d", resp.Status)
		default:
			entry.Status = resp.Status
		}
		if err := e.d.Store.SettleAudit(ctx, entry); err != nil {
			e.d.Log.Error("auditing a dismissal", "run", r.ID, "err", err)
		}
		if entry.Outcome != core.AuditOK {
			e.alert(ctx, "github", fmt.Sprintf("Dismissing a stale approval on %s failed: %s", key, entry.Reason), &key)
		}
	}
}

// reviewLink is ": <url>" of the review the run posted, if it posted one.
func (e *Engine) reviewLink(ctx context.Context, r *core.Run) string {
	entries, err := e.d.Store.RunAudit(ctx, r.ID)
	if err != nil {
		return ""
	}
	for i := len(entries) - 1; i >= 0; i-- {
		if en := entries[i]; en.Outcome == core.AuditOK && en.ResponseURL != "" {
			return ": " + en.ResponseURL
		}
	}
	return ""
}

// grants reports whether the agent's grant lists action under act:.
func grants(cfg *config.Config, agent, action string) bool {
	g := cfg.Agents[agent]
	if g == nil {
		return false
	}
	for _, en := range g.Act {
		if en.Action == action {
			return true
		}
	}
	return false
}
