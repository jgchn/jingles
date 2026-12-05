package proxy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
	"github.com/jgchn/jingles/engine/internal/policy"
)

// markerPages bounds the search for a marker across one list of a subject's
// comments or reviews.
const markerPages = 30

// findMarker looks for a body ending in marker among the subject's comments and
// reviews that owner wrote, and returns that item, or nil when it is not there.
// Jingles posts as the owner; a marker in anyone else's text is pasted, as
// marked() in scopes holds.
func (p *Proxy) findMarker(ctx context.Context, run *core.Run, owner, marker string) (map[string]any, error) {
	want, ok := policy.ParseMarker(marker)
	if !ok {
		return nil, fmt.Errorf("%q is not a marker", marker)
	}
	k := run.Subject
	lists := []string{fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=100", github.RefOf(k).Repo, github.RefOf(k).Number)}
	if run.Subject.Kind == core.KindPR {
		lists = append(lists,
			fmt.Sprintf("/repos/%s/pulls/%d/comments?per_page=100", github.RefOf(k).Repo, github.RefOf(k).Number),
			fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=100", github.RefOf(k).Repo, github.RefOf(k).Number))
	}
	for _, path := range lists {
		items, err := p.getAll(ctx, path, markerPages)
		if err != nil {
			return nil, err
		}
		// Newest last on GitHub; a retry's marker would be newer, so search back.
		for i := len(items) - 1; i >= 0; i-- {
			it, _ := items[i].(map[string]any)
			body, _ := it["body"].(string)
			if m, ok := policy.TrailingMarker(body); ok && m == want && authoredBy(it, owner) {
				return it, nil
			}
		}
	}
	return nil, nil
}

// authoredBy reports whether a REST item (user.login) or GraphQL one
// (author.login) is owner's; GitHub logins ignore case.
func authoredBy(item map[string]any, owner string) bool {
	for _, k := range []string{"user", "author"} {
		u, _ := item[k].(map[string]any)
		if login, _ := u["login"].(string); login != "" {
			return owner != "" && strings.EqualFold(login, owner)
		}
	}
	return false
}

// alreadyPosted reports whether this agent posted the same normalized body as
// this action on this subject at this head, in this run or an earlier one. An
// earlier post of unknown outcome is settled first, by its marker.
func (p *Proxy) alreadyPosted(ctx context.Context, c *call, action, body string) (bool, error) {
	entries, err := p.d.Store.SubjectAudit(ctx, c.run.Subject, c.run.Agent, action)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		m, ok := policy.ParseMarker(e.Marker)
		if e.Body != body || !ok || m.SHA != c.run.Version {
			continue
		}
		switch e.Outcome {
		case core.AuditOK, core.AuditPending:
			return true, nil
		case core.AuditUnknown:
			run, err := p.d.Store.GetRun(ctx, e.RunID)
			if err != nil {
				return false, err
			}
			landed, err := p.settleByMarker(ctx, run, c.cfg.Owner, e)
			if err != nil || landed {
				return landed, err
			}
		}
	}
	return false, nil
}

// settleByMarker settles an entry of unknown outcome by its marker: found is ok,
// missing from the subject is failed. A post elsewhere in the repo (target: repo)
// stays unknown, since its absence from the subject proves nothing; it still
// blocks the same post at this head.
func (p *Proxy) settleByMarker(ctx context.Context, run *core.Run, owner string, e *core.AuditEntry) (bool, error) {
	found, err := p.findMarker(ctx, run, owner, e.Marker)
	if err != nil {
		return false, err
	}
	if found != nil {
		e.Outcome, e.Reason = core.AuditOK, "settled: its marker is on the subject"
		e.ResponseID, e.ResponseURL = itemID(found)
		return true, p.d.Store.SettleAudit(ctx, e)
	}
	if !onSubject(e.Path, github.RefOf(run.Subject).Number) {
		return false, nil
	}
	e.Outcome, e.Reason = core.AuditFailed, "settled: its marker is not on the subject"
	return false, p.d.Store.SettleAudit(ctx, e)
}

// Reconcile settles the calls a crash or restart left pending or unknown, as
// today's reconcile_posting does; run it once at startup, before serving. Posts
// are settled by their markers. Everything else is marked failed: resolves,
// reactions, reruns, and reads are idempotent on GitHub, so a retry is safe, and
// the built-ins reconcile their own work. Entries GitHub cannot be asked about now
// stay as they are, for the next startup or the next identical post.
func (p *Proxy) Reconcile(ctx context.Context) error {
	entries, err := p.d.Store.UnsettledAudit(ctx)
	if err != nil {
		return err
	}
	cfg := p.d.Config()
	var errs []error
	for _, e := range entries {
		a := cfg.Actions(e.Subject.Origin)[e.Action]
		switch {
		case a != nil && a.Builtin != "":
			e.Outcome, e.Reason = core.AuditFailed, "interrupted; the "+a.Builtin+" built-in reconciles its own work"
		case e.Marker == "" || e.Method != "POST":
			e.Outcome, e.Reason = core.AuditFailed, "interrupted; it is no post a marker can settle"
		default:
			run, err := p.d.Store.GetRun(ctx, e.RunID)
			if err == nil {
				_, err = p.settleByMarker(ctx, run, cfg.Owner, e)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("run %d call %d: %w", e.RunID, e.Seq, err))
			}
			continue
		}
		if err := p.d.Store.SettleAudit(ctx, e); err != nil {
			errs = append(errs, fmt.Errorf("run %d call %d: %w", e.RunID, e.Seq, err))
		}
	}
	return errors.Join(errs...)
}
