// Package jingles is the built-in jingles API: read-only access, through
// api-proxy, to the engine's own record of what its agents did. It serves
//
//	GET /jingles/runs?since=<RFC3339>&until=<RFC3339>&agent=<name>&after=<cursor>&limit=<n>
//	GET /jingles/audit?since=...&until=...&agent=...&after=...&limit=...
//
// as jingles.runs.read and jingles.audit.read. A run row is what a person sees
// in a summary (agent, subject, state, result line, times, cost); an audit row
// is what was asked and what became of it. Neither ever carries a transcript, a
// prompt, a token, a request body, or a header: what an agent wrote stays with
// the run's subject, and secrets stay in the engine.
//
// It has no connection in config.yaml, since it reaches nothing outside and
// needs no secret; the controller opens it over its store.
package jingles

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/core"
)

// Name is the API's name, and the first segment of its paths.
const Name = "jingles"

const (
	ActionRuns  = "jingles.runs.read"
	ActionAudit = "jingles.audit.read"
	// Target is what both actions reach: the engine's own data, as a whole. It
	// has no repo, so a grant off the subject's connection needs no target: or
	// scope; the action names what it reads, as slack.post names its webhook.
	Target = "engine"
)

const (
	// MaxWindow bounds since..until, so one call reads at most a month.
	MaxWindow = 31 * 24 * time.Hour
	// DefaultLimit and MaxLimit bound the rows of one page.
	DefaultLimit = 200
	MaxLimit     = 500
	maxText      = 200 // bytes of an error or summary kept per row
)

func init() {
	adapter.Register(adapter.Info{
		Name:         Name,
		Capabilities: []adapter.Capability{adapter.CapAPI},
		Builtin:      true,
		Actions:      Actions,
		Open: func(context.Context, adapter.Connection) (any, error) {
			return nil, errors.New("the jingles API is opened by the controller, over its store")
		},
	})
}

// Actions is Info.Actions: two reads, nothing to configure.
func Actions(map[string]map[string]any, []string) (map[string]adapter.ActionSpec, error) {
	spec := adapter.ActionSpec{Read: true, Target: Target, Settings: map[string]any{}}
	return map[string]adapter.ActionSpec{ActionRuns: spec, ActionAudit: spec}, nil
}

// Reader is the part of the store the API reads, and nothing that writes.
type Reader interface {
	RunsQueued(ctx context.Context, since, until time.Time, agent string, after int64, limit int) ([]*core.Run, error)
	AuditBetween(ctx context.Context, since, until time.Time, agent string, afterRun int64, afterSeq, limit int) ([]*core.AuditEntry, error)
	GetSubject(ctx context.Context, key core.SubjectKey) (core.Snapshot, error)
}

// API is the open jingles API.
type API struct {
	r     Reader
	clock core.Clock
}

var _ adapter.API = (*API)(nil)

// New is the API over r; clock gives until's default, now.
func New(r Reader, clock core.Clock) *API {
	if clock == nil {
		clock = core.SystemClock{}
	}
	return &API{r: r, clock: clock}
}

// Run is one row of /runs.
type Run struct {
	ID        int64      `json:"id"`
	Agent     string     `json:"agent"`
	Subject   string     `json:"subject"`
	Label     string     `json:"label,omitempty"`
	URL       string     `json:"url,omitempty"`
	Trigger   string     `json:"trigger"`
	State     string     `json:"state"`
	EndState  string     `json:"end_state,omitempty"`
	Detail    string     `json:"detail,omitempty"`
	Error     string     `json:"error,omitempty"`
	QueuedAt  time.Time  `json:"queued_at"`
	StartedAt *time.Time `json:"started_at,omitempty"`
	EndedAt   *time.Time `json:"ended_at,omitempty"`
	Seconds   float64    `json:"duration_s,omitempty"`
	CostUSD   float64    `json:"cost_usd,omitempty"`
}

// Audit is one row of /audit.
type Audit struct {
	RunID       int64     `json:"run_id"`
	Seq         int       `json:"seq"`
	At          time.Time `json:"at"`
	Agent       string    `json:"agent"`
	Subject     string    `json:"subject"`
	Action      string    `json:"action,omitempty"`
	Outcome     string    `json:"outcome"`
	Reason      string    `json:"reason,omitempty"`
	Summary     string    `json:"summary,omitempty"`
	ResponseURL string    `json:"response_url,omitempty"`
}

// page is a query's window and place.
type page struct {
	since, until time.Time
	agent        string
	after        string
	limit        int
}

// Handle serves one call.
func (a *API) Handle(ctx context.Context, call adapter.Call, grant adapter.Grant) (adapter.Response, error) {
	e := call.Log.Entry()
	action := map[string]string{"/runs": ActionRuns, "/audit": ActionAudit}[call.Path]
	if call.Method != http.MethodGet || action == "" || call.RawPath != "" {
		return refuse(e, http.StatusNotFound, "the jingles API serves GET /jingles/runs and GET /jingles/audit"), nil
	}
	e.Action = action
	if !slices.ContainsFunc(grant.Read, func(r adapter.Act) bool { return r.Action == action }) {
		return refuse(e, http.StatusForbidden, fmt.Sprintf("agent %s has no grant for %s", grant.Agent, action)), nil
	}
	p, err := a.parse(call.RawQuery)
	if err != nil {
		return refuse(e, http.StatusBadRequest, err.Error()), nil
	}
	e.Summary = fmt.Sprintf("%s from %s to %s", strings.TrimPrefix(call.Path, "/"),
		p.since.Format(time.RFC3339), p.until.Format(time.RFC3339))
	if err := call.Log.Count(ctx); err != nil {
		return refuse(e, http.StatusTooManyRequests, err.Error()), nil
	}
	var body any
	if action == ActionRuns {
		body, err = a.runs(ctx, p)
	} else {
		body, err = a.audit(ctx, p)
	}
	if errors.Is(err, errCursor) {
		return refuse(e, http.StatusBadRequest, err.Error()), nil
	}
	if err != nil {
		e.Outcome, e.Reason = core.AuditFailed, "cannot read the store"
		return reply(e, http.StatusInternalServerError, core.Refusal{Refused: e.Reason, Action: action}), nil
	}
	e.Outcome, e.Status = core.AuditOK, http.StatusOK
	return reply(e, http.StatusOK, body), nil
}

// Settle has nothing to do: every call is a read, settled when it answers.
func (a *API) Settle(context.Context, []*core.AuditEntry) error { return nil }

var errCursor = errors.New("after: want the next value of the previous page")

func (a *API) parse(raw string) (page, error) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return page{}, errors.New("cannot read the query")
	}
	for k := range q {
		if !slices.Contains([]string{"since", "until", "agent", "after", "limit"}, k) {
			return page{}, fmt.Errorf("unknown parameter %s (since, until, agent, after, limit)", k)
		}
	}
	p := page{agent: q.Get("agent"), after: q.Get("after"), limit: DefaultLimit, until: a.clock.Now()}
	if p.since, err = time.Parse(time.RFC3339, q.Get("since")); err != nil {
		return page{}, errors.New("since: required, an RFC 3339 time")
	}
	if s := q.Get("until"); s != "" {
		if p.until, err = time.Parse(time.RFC3339, s); err != nil {
			return page{}, errors.New("until: an RFC 3339 time")
		}
	}
	switch w := p.until.Sub(p.since); {
	case w <= 0:
		return page{}, errors.New("since must be before until")
	case w > MaxWindow:
		return page{}, fmt.Errorf("the window is at most %d days; page through longer spans", int(MaxWindow.Hours()/24))
	}
	if s := q.Get("limit"); s != "" {
		if p.limit, err = strconv.Atoi(s); err != nil || p.limit < 1 || p.limit > MaxLimit {
			return page{}, fmt.Errorf("limit: 1 to %d", MaxLimit)
		}
	}
	return p, nil
}

func (a *API) runs(ctx context.Context, p page) (any, error) {
	var after int64
	if p.after != "" {
		var err error
		if after, err = strconv.ParseInt(p.after, 10, 64); err != nil || after < 0 {
			return nil, errCursor
		}
	}
	rs, err := a.r.RunsQueued(ctx, p.since, p.until, p.agent, after, p.limit+1)
	if err != nil {
		return nil, err
	}
	next := ""
	if len(rs) > p.limit {
		rs = rs[:p.limit]
		next = strconv.FormatInt(rs[len(rs)-1].ID, 10)
	}
	out := make([]Run, 0, len(rs))
	labels := map[core.SubjectKey][2]string{}
	for _, r := range rs {
		row := Run{
			ID: r.ID, Agent: r.Agent, Subject: r.Subject.String(), Trigger: r.Trigger,
			State: string(r.Status), EndState: r.EndState, Detail: clip(r.Detail), Error: clip(r.Error),
			QueuedAt: r.CreatedAt.UTC(), StartedAt: timePtr(r.StartedAt), EndedAt: timePtr(r.EndedAt),
			CostUSD: r.CostUSD,
		}
		if !r.StartedAt.IsZero() && !r.EndedAt.IsZero() {
			row.Seconds = r.EndedAt.Sub(r.StartedAt).Round(time.Second).Seconds()
		}
		l, ok := labels[r.Subject]
		if !ok {
			// A subject retention dropped has no label; its key still names it.
			if snap, err := a.r.GetSubject(ctx, r.Subject); err == nil {
				l = [2]string{snap.Label(), snap.URL()}
			}
			labels[r.Subject] = l
		}
		row.Label, row.URL = l[0], l[1]
		out = append(out, row)
	}
	return map[string]any{"runs": out, "next": next}, nil
}

func (a *API) audit(ctx context.Context, p page) (any, error) {
	var run int64
	var seq int
	if p.after != "" {
		r, s, ok := strings.Cut(p.after, ".")
		var err1, err2 error
		run, err1 = strconv.ParseInt(r, 10, 64)
		seq, err2 = strconv.Atoi(s)
		if !ok || err1 != nil || err2 != nil {
			return nil, errCursor
		}
	}
	es, err := a.r.AuditBetween(ctx, p.since, p.until, p.agent, run, seq, p.limit+1)
	if err != nil {
		return nil, err
	}
	next := ""
	if len(es) > p.limit {
		es = es[:p.limit]
		last := es[len(es)-1]
		next = fmt.Sprintf("%d.%d", last.RunID, last.Seq)
	}
	out := make([]Audit, 0, len(es))
	for _, e := range es {
		out = append(out, Audit{
			RunID: e.RunID, Seq: e.Seq, At: e.At.UTC(), Agent: e.Agent, Subject: e.Subject.String(),
			Action: e.Action, Outcome: string(e.Outcome), Reason: clip(e.Reason), Summary: clip(e.Summary),
			ResponseURL: e.ResponseURL,
		})
	}
	return map[string]any{"audit": out, "next": next}, nil
}

func clip(s string) string {
	if len(s) <= maxText {
		return s
	}
	return strings.ToValidUTF8(s[:maxText], "") + "..."
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func refuse(e *core.AuditEntry, status int, reason string) adapter.Response {
	e.Outcome, e.Reason = core.AuditRefused, reason
	return reply(e, status, core.Refusal{Refused: reason, Action: e.Action})
}

func reply(e *core.AuditEntry, status int, v any) adapter.Response {
	b, _ := json.Marshal(v)
	return adapter.Response{
		Status: status, Body: b, Action: e.Action,
		Header: http.Header{"Content-Type": {"application/json; charset=utf-8"}},
	}
}
