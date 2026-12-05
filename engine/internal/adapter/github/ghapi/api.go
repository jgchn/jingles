// Package ghapi is the GitHub adapter's API: the GitHub half of api-proxy. The
// core's front half (internal/proxy) finds the run, routes /<connection>/... here,
// counts, and writes the audit log; this half classifies each REST or GraphQL call
// into exactly one action of the connection's vocabulary, binds it to the run's
// subject (or, off the subject's connection, to the connection's repos), checks
// its scope, marks it, and forwards it, hands it to a built-in, or refuses it with
// a core.Refusal.
//
// It lives beside the adapter rather than in it because it still reads the global
// config for its connection's vocabulary and scopes, whose types config defines,
// and config's tests load the GitHub adapter to check connections. TODO: carry
// the vocabulary and scopes in adapter.Connection, and fold this in.
package ghapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter"
	ghadapter "github.com/jgchn/jingles/engine/internal/adapter/github"
	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/adapter/github/markers"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/policy"
	"github.com/jgchn/jingles/engine/internal/store"
)

// Snapshots gives the engine's built-in snapshots of a subject.
type Snapshots interface {
	// Subject is the subject's newest snapshot. It is read on every call, so it may
	// be served from the watch's latest snapshot; approvals re-read the head in
	// their scope as well.
	Subject(ctx context.Context, kind core.SubjectKind, key core.SubjectKey) (core.Snapshot, error)
	// CI is the head's CI state with ignoreChecks left out (DESIGN 4.3).
	CI(ctx context.Context, key core.SubjectKey, ignoreChecks []string) (ghclient.CI, error)
}

// Delivery is a review handed to the review-delivery built-in instead of being
// forwarded: classified, bound, counted, scoped, and with its body fields stripped
// and marked.
type Delivery struct {
	Run     *core.Run
	Mode    ghadapter.Mode // manual: deliver as my pending review, with no event
	Request *Request
	Marker  markers.Marker
}

// ReviewDelivery is the built-in behind pr.review and pr.approve. Its response goes
// back to the agent as is; a *RefusalError refuses with its reason.
type ReviewDelivery interface {
	Deliver(ctx context.Context, d Delivery) (*core.Response, error)
}

// Pusher is the built-in behind pr.push and repo.branch.create: it runs the push
// checks and pushes the run's bundle with the write token. A *RefusalError refuses
// with its reason, for example 409 when the head moved.
type Pusher interface {
	Push(ctx context.Context, run *core.Run, req core.PushRequest) (*core.PushResult, error)
}

// Judge is one LLM call with no tools: does input meet criteria?
type Judge interface {
	Judge(ctx context.Context, criteria string, input []string) (bool, error)
}

// Verifier runs a verify scope's script in a sandbox pod. env holds its inputs by
// upper-case name (BASE, NEW), each already checked against its declared shape.
type Verifier interface {
	Verify(ctx context.Context, run *core.Run, v config.Verify, env map[string]string) (bool, error)
}

// RefusalError is how a built-in refuses: Status is 403 (not allowed) or 409
// (allowed, but not now), and Reason is shown to the agent.
type RefusalError struct {
	Status int
	Reason string
}

func (e *RefusalError) Error() string { return e.Reason }

// Deps is what one connection's API runs on. Config and AgentSets are funcs
// because both reload while it runs.
type Deps struct {
	Conn      string // the connection's name
	Store     *store.Store
	GitHub    core.GitHub // must not follow redirects: reads follow them only to declared hosts
	Snapshots Snapshots
	Reviews   ReviewDelivery
	Pusher    Pusher
	Judge     Judge
	Verifier  Verifier
	Config    func() *config.Config
	// AgentSets returns the agents ConfigMap a run pinned, by name.
	AgentSets func(configMap string) (*agentfile.Set, error)
	Clock     core.Clock
	// HTTP fetches redirect targets (Actions log blobs) without a token; nil means
	// http.DefaultClient.
	HTTP *http.Client
	// Sleep waits between retry_while attempts; nil means a real timer.
	Sleep func(ctx context.Context, d time.Duration) error
	Log   *slog.Logger
}

// API is one GitHub connection's adapter.API.
type API struct {
	d Deps
}

var _ adapter.API = (*API)(nil)

// New returns the API over d, filling in defaults for the optional fields.
func New(d Deps) *API {
	if d.Clock == nil {
		d.Clock = core.SystemClock{}
	}
	if d.HTTP == nil {
		d.HTTP = http.DefaultClient
	}
	if d.Sleep == nil {
		d.Sleep = sleep
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &API{d: d}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Conn is an open GitHub connection with its API: what the controller opens for a
// github connection.
type Conn struct {
	*ghadapter.Conn
	*API
}

// Open opens connection c with ghadapter.Open, and its API over the same client.
// d's Conn, GitHub, Snapshots, and (from host.Reviews) Reviews are filled in;
// pusher, when set, makes d.Pusher from the client and the write token.
func Open(ctx context.Context, c adapter.Connection, host ghadapter.Host, d Deps, pusher func(client *ghclient.Client, token string) Pusher) (*Conn, error) {
	conn, err := ghadapter.Open(ctx, c, host)
	if err != nil {
		return nil, err
	}
	client := conn.Client()
	d.Conn, d.GitHub = c.Name, client
	d.Snapshots = &StoredSnapshots{Store: d.Store, GitHub: client, Config: d.Config}
	// Review delivery is the connection's Upkeep and the built-in behind
	// pr.review; one factory makes both.
	if host.Reviews != nil {
		d.Reviews, _ = host.Reviews(client).(ReviewDelivery)
	}
	// TODO(adapter split 4b): the push built-in moves into the adapter.
	if pusher != nil {
		d.Pusher = pusher(client, strings.TrimSpace(string(c.Secrets["write"])))
	}
	return NewConn(conn, d), nil
}

// NewConn is conn with an API over d, whose Conn must name it.
func NewConn(conn *ghadapter.Conn, d Deps) *Conn { return &Conn{Conn: conn, API: New(d)} }

// Handle serves one call routed to the connection.
func (p *API) Handle(ctx context.Context, ac adapter.Call, grant adapter.Grant) (adapter.Response, error) {
	w := &recorder{header: http.Header{}}
	r := &http.Request{
		Method: ac.Method,
		URL:    &url.URL{Path: ac.Path, RawPath: ac.RawPath, RawQuery: ac.RawQuery},
		Header: ac.Header,
		Body:   io.NopCloser(bytes.NewReader(ac.Body)),
	}
	if r.Header == nil {
		r.Header = http.Header{}
	}
	c := &call{
		run: ac.Run, cfg: p.d.Config(), conn: p.d.Conn, own: ac.Own(p.d.Conn), grant: grant,
		log: ac.Log, entry: ac.Log.Entry(),
		targets: map[int]map[string]any{}, nodes: map[string]*Node{}, accept: r.Header.Get("Accept"),
	}
	switch {
	case ac.Path == graphQLPath:
		p.serveGitHub(ctx, w, r, c, true)
	case ac.Path == core.PushPath:
		p.servePush(ctx, w, r, c)
	default:
		p.serveGitHub(ctx, w, r, c, false)
	}
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return adapter.Response{Status: w.status, Header: w.header, Body: w.body.Bytes(), Action: c.entry.Action}, nil
}

// graphQLPath is GraphQL's path under /<connection>.
const graphQLPath = "/graphql"

// recorder is the http.ResponseWriter the call's handlers answer into.
type recorder struct {
	status int
	header http.Header
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header { return r.header }

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
}

func (r *recorder) Write(b []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.body.Write(b)
}

// call is one request's state as it goes through the checks.
type call struct {
	run   *core.Run
	cfg   *config.Config
	conn  string
	own   bool // the run's subject is on this connection
	grant adapter.Grant
	log   adapter.Ledger
	entry *core.AuditEntry // log's
	snap  core.Snapshot
	// subject is snap.CEL(); nil off the subject's connection, where there is
	// no subject to bind to.
	subject map[string]any
	targets map[int]map[string]any
	nodes   map[string]*Node
	accept  string // the agent's Accept header
}

func (c *call) readEntry(action string) *adapter.Act { return entry(c.grant.Read, action) }
func (c *call) actEntry(action string) *adapter.Act  { return entry(c.grant.Act, action) }

func entry(es []adapter.Act, action string) *adapter.Act {
	for i := range es {
		if es[i].Action == action {
			return &es[i]
		}
	}
	return nil
}

// repoWide reports whether any entry may name another number than the subject's
// (target: repo).
func (c *call) repoWide() bool {
	for _, es := range [][]adapter.Act{c.grant.Read, c.grant.Act} {
		for _, e := range es {
			if e.Target == config.TargetRepo {
				return true
			}
		}
	}
	return false
}

// mode is the posting mode of the run's subject on this connection, by author.
func (c *call) mode(author string) ghadapter.Mode {
	set, _ := ghadapter.DecodeFileSettings(c.cfg.Settings(c.conn)) // checked at load
	return set.Mode(author)
}

// inRepos reports whether repo is one the grant reaches on this connection: its
// repos, else the connection's.
func (c *call) inRepos(repo string) bool {
	repos := c.grant.Repos
	if len(repos) == 0 {
		repos = c.cfg.Repos(c.conn)
	}
	return watched(repos, repo)
}

// prepare loads what every call needs. On the subject's connection that is the
// subject's snapshot and the grant's subjects: predicate, checked on every call;
// off it there is no subject here to load.
func (p *API) prepare(ctx context.Context, c *call) *refusal {
	if !c.own {
		return nil
	}
	snap, err := p.d.Snapshots.Subject(ctx, c.run.Subject.Kind, c.run.Subject)
	if err != nil {
		return deny("cannot read %s: %v", c.run.Subject, err)
	}
	c.snap, c.subject = snap, snap.CEL()
	// The compiled predicate; grant.Subjects is its source.
	if g := c.cfg.Grant(c.run.Agent, c.conn); g != nil && !g.Subjects.IsZero() {
		ok, err := g.Subjects.Bool(ctx, map[string]any{
			policy.VarSubject: c.subject, policy.VarMe: c.cfg.Owner, policy.VarConfig: c.cfg.Values(c.conn),
		})
		if err != nil || !ok {
			return deny("%s is outside %s's grant (subjects: %s)", c.run.Subject, c.run.Agent, g.Subjects.Source)
		}
	}
	return nil
}

// refusal is a no, with the status the agent gets.
type refusal struct {
	status int
	reason string
}

func deny(format string, args ...any) *refusal {
	return &refusal{status: http.StatusForbidden, reason: fmt.Sprintf(format, args...)}
}

func notNow(format string, args ...any) *refusal {
	return &refusal{status: http.StatusConflict, reason: fmt.Sprintf(format, args...)}
}

// fromBuiltin turns a built-in's error into a refusal: its own, or a failure.
func fromBuiltin(err error) (*refusal, bool) {
	var re *RefusalError
	if errors.As(err, &re) {
		status := re.Status
		if status != http.StatusConflict {
			status = http.StatusForbidden
		}
		return &refusal{status: status, reason: re.Reason}, true
	}
	return &refusal{status: http.StatusBadGateway, reason: err.Error()}, false
}

// refuse sets the refusal as the call's outcome and answers with it.
func (p *API) refuse(_ context.Context, w http.ResponseWriter, c *call, ref *refusal) {
	c.entry.Outcome, c.entry.Reason = core.AuditRefused, ref.reason
	writeJSON(w, ref.status, core.Refusal{Refused: ref.reason, Action: c.entry.Action})
}

// fail sets the outcome of a call that was allowed but did not go through, and
// answers.
func (p *API) fail(_ context.Context, w http.ResponseWriter, c *call, outcome core.AuditOutcome, ref *refusal) {
	c.entry.Outcome, c.entry.Reason = outcome, ref.reason
	writeJSON(w, ref.status, core.Refusal{Refused: ref.reason, Action: c.entry.Action})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeResponse passes GitHub's answer on unchanged, with the headers an agent's
// client needs. Link URLs point back at the proxy's /<connection>, since agent
// pods cannot reach GitHub.
func writeResponse(w http.ResponseWriter, c *call, resp *core.Response) {
	for _, h := range []string{"Content-Type", "Link", "Location", "ETag", "X-RateLimit-Remaining", "X-RateLimit-Reset"} {
		v := resp.Header.Get(h)
		if v == "" {
			continue
		}
		if h == "Link" {
			v = strings.ReplaceAll(v, githubAPI, "/"+c.conn)
		}
		w.Header().Set(h, v)
	}
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

// githubAPI is the root GitHub's Link headers name.
const githubAPI = "https://api.github.com"
