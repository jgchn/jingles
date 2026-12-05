package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
	"github.com/jgchn/jingles/engine/internal/policy"
)

// endAction carries out the do: of the state a run ended in. Its grant entry is
// checked again here, since the grant can change after the agent file loaded.
func (e *Engine) endAction(ctx context.Context, cfg *config.Config, a *agentfile.Agent, r *core.Run, state string, snap core.Snapshot) {
	end := a.Ends[state]
	if end == nil || end.Do == "" {
		return
	}
	act := agentfile.EndActions[end.Do]
	if !grants(cfg, a.Name, r.Subject.Origin, act.Grant) {
		key := r.Subject
		e.alert(ctx, "config", fmt.Sprintf("%s: ends.%s.do: %s needs %s in its grant; skipped on %s", a.Name, state, end.Do, act.Grant, key), &key)
		return
	}
	switch end.Do {
	case "github.dismiss_stale_approvals":
		e.dismissStale(ctx, cfg, act.Grant, r, snap)
	}
}

// dismissStale is github.dismiss_stale_approvals: Jingles' own approvals of PR
// heads older than the run's are dismissed. Each dismissal goes through the audit
// log as action, with the run's marker, as every write does; in manual mode it is
// skipped like every other action.
func (e *Engine) dismissStale(ctx context.Context, cfg *config.Config, action string, r *core.Run, snap core.Snapshot) {
	if r.Subject.Kind != core.KindPR || !isOpen(snap.CEL()) || cfg.PostingMode(r.Subject.Origin, author(snap)) != config.ModeAuto {
		return
	}
	key := r.Subject
	reviews, err := e.d.GitHub.MarkedReviews(ctx, github.RefOf(key))
	if err != nil {
		e.githubAlert(ctx, "Reading Jingles' approvals of "+key.String(), err)
		return
	}
	link := e.reviewLink(ctx, r)
	for _, rv := range reviews {
		if rv.State != "APPROVED" || rv.CommitID == r.Version {
			continue
		}
		path := fmt.Sprintf("/repos/%s/pulls/%d/reviews/%d/dismissals", github.RefOf(key).Repo, github.RefOf(key).Number, rv.ID)
		entry := &core.AuditEntry{
			RunID: r.ID, At: e.now(), Agent: r.Agent, Subject: key, Action: action,
			Method: http.MethodPut, Path: core.ProxyGitHubPrefix + path, Outcome: core.AuditPending,
			Summary: fmt.Sprintf("%s: dismiss approval %d of %s (end action)", action, rv.ID, short(rv.CommitID)),
		}
		if err := e.d.Store.AppendAudit(ctx, entry); err != nil {
			e.d.Log.Error("auditing a dismissal", "run", r.ID, "err", err)
			return
		}
		m := policy.Marker{Agent: r.Agent, Run: r.ID, Call: entry.Seq, SHA: r.Version}
		msg := policy.WithMarker(fmt.Sprintf("A newer commit (%s) isn't ready to merge yet%s", short(r.Version), link), m)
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
