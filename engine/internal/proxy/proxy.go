// Package proxy is api-proxy (generic-agents.md Parts 3 to 5): the GitHub-shaped
// proxy that alone holds Jingles' tokens and enforces each agent's grant. A run's
// pod calls it with its per-run token. Every request is classified into exactly one
// action of the vocabulary, bound to the run's subject, counted, checked by its
// scope, and given the run's marker, then forwarded, handed to a built-in, or
// refused with a core.Refusal. Every call is audited.
package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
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
	CI(ctx context.Context, key core.SubjectKey, ignoreChecks []string) (github.CI, error)
}

// Delivery is a review handed to the review-delivery built-in instead of being
// forwarded: classified, bound, counted, scoped, and with its body fields stripped
// and marked.
type Delivery struct {
	Run     *core.Run
	Mode    config.Mode // manual: deliver as my pending review, with no event
	Request *Request
	Marker  policy.Marker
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

// Deps is what the proxy runs on. Config and AgentSets are funcs because both
// reload while the proxy runs.
type Deps struct {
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

// Proxy serves the core contract's api-proxy paths.
type Proxy struct {
	d     Deps
	mu    sync.Mutex
	locks map[int64]*runLock
}

type runLock struct {
	mu   sync.Mutex
	refs int
}

// New returns a proxy over d, filling in defaults for the optional fields.
func New(d Deps) *Proxy {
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
	return &Proxy{d: d, locks: map[int64]*runLock{}}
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

// HashToken is how a per-run token is stored (core.Run.TokenHash): hex sha256.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// lockRun serializes one run's writes, so two concurrent calls cannot both pass a
// count or idempotency check before either is recorded.
func (p *Proxy) lockRun(id int64) (unlock func()) {
	p.mu.Lock()
	l := p.locks[id]
	if l == nil {
		l = &runLock{}
		p.locks[id] = l
	}
	l.refs++
	p.mu.Unlock()
	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		p.mu.Lock()
		if l.refs--; l.refs == 0 {
			delete(p.locks, id)
		}
		p.mu.Unlock()
	}
}

var errUnauthorized = errors.New("unknown run token")

// authenticate finds the run the bearer token belongs to, and returns the token.
func (p *Proxy) authenticate(ctx context.Context, r *http.Request) (*core.Run, string, error) {
	token, ok := strings.CutPrefix(r.Header.Get(core.RunTokenHeader), "Bearer ")
	token = strings.TrimSpace(token)
	if !ok || token == "" {
		return nil, "", errUnauthorized
	}
	hash := HashToken(token)
	run, err := p.d.Store.RunByTokenHash(ctx, hash)
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", errUnauthorized
	}
	if err != nil {
		return nil, "", err
	}
	// The lookup is by hash, so its timing reveals nothing about the token; the
	// compare guards against a store that matched loosely.
	if subtle.ConstantTimeCompare([]byte(run.TokenHash), []byte(hash)) != 1 {
		return nil, "", errUnauthorized
	}
	return run, token, nil
}

// carriesToken reports whether a request carries its own run token anywhere but
// the header that authenticates it. It is a backstop for a token an agent managed
// to read: such a request is never sent on, audited, or quoted. Bodies are also
// checked decoded, so JSON escapes cannot hide the token, and case is ignored.
func carriesToken(r *http.Request, token string) (bool, error) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	r.Body = io.NopCloser(bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	texts := []string{r.URL.RawPath, r.URL.Path, r.URL.RawQuery, string(body)}
	if q, err := url.QueryUnescape(r.URL.RawQuery); err == nil {
		texts = append(texts, q)
	}
	if v, err := core.DecodeJSON(body); err == nil {
		var b bytes.Buffer
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(v)
		texts = append(texts, b.String())
	}
	for k, vs := range r.Header {
		if k != core.RunTokenHeader {
			texts = append(texts, vs...)
		}
	}
	token = strings.ToLower(token)
	for _, s := range texts {
		if strings.Contains(strings.ToLower(s), token) {
			return true, nil
		}
	}
	return false, nil
}

// ServeHTTP routes the contract's paths: ProxyGraphQLPath, ProxyGitHubPrefix (REST),
// ProxyPushPath, and ProxyStatePath.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	run, token, err := p.authenticate(ctx, r)
	if errors.Is(err, errUnauthorized) {
		writeJSON(w, http.StatusUnauthorized, core.Refusal{Refused: "unknown run token"})
		return
	}
	if err != nil {
		p.d.Log.Error("api-proxy: looking up a run token", "err", err)
		writeJSON(w, http.StatusInternalServerError, core.Refusal{Refused: "the proxy cannot read its state"})
		return
	}
	c := p.newCall(run, r)
	switch leaks, err := carriesToken(r, token); {
	case err != nil:
		p.refuse(ctx, w, c, &refusal{status: http.StatusBadRequest, reason: "cannot read the request"})
		return
	case leaks:
		c.entry.Path = "" // it holds the token
		p.refuse(ctx, w, c, deny("the request carries this run's own token, which is never sent on"))
		return
	}
	if !run.Status.Active() {
		p.refuse(ctx, w, c, deny("run %d is %s, not active", run.ID, run.Status))
		return
	}
	path := r.URL.Path
	switch {
	case path == core.ProxyGraphQLPath:
		p.serveGitHub(ctx, w, r, c, true)
	case strings.HasPrefix(path, core.ProxyGitHubPrefix+"/"):
		p.serveGitHub(ctx, w, r, c, false)
	case path == core.ProxyPushPath:
		p.servePush(ctx, w, r, c)
	case path == core.ProxyStatePath:
		p.serveState(ctx, w, r, c)
	default:
		p.refuse(ctx, w, c, &refusal{status: http.StatusNotFound, reason: "api-proxy serves no " + path})
	}
}

// call is one request's state as it goes through the checks, and its audit entry.
type call struct {
	run      *core.Run
	cfg      *config.Config
	grant    *config.Grant
	snap     core.Snapshot
	subject  map[string]any // snap.CEL()
	targets  map[int]map[string]any
	nodes    map[string]*Node
	accept   string // the agent's Accept header
	entry    core.AuditEntry
	appended bool
}

func (p *Proxy) newCall(run *core.Run, r *http.Request) *call {
	path := r.URL.Path
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	return &call{
		run: run, cfg: p.d.Config(),
		targets: map[int]map[string]any{}, nodes: map[string]*Node{}, accept: r.Header.Get("Accept"),
		entry: core.AuditEntry{
			RunID: run.ID, At: p.d.Clock.Now(), Agent: run.Agent, Subject: run.Subject,
			Method: r.Method, Path: path,
		},
	}
}

// conn is the connection the call is on. The proxy serves only the subject's own
// connection until it routes /<connection>/ (a later change).
func (c *call) conn() string { return c.run.Subject.Origin }

// prepare loads what every GitHub-facing call needs: the grant, the subject's
// snapshot, and the grant's subjects: predicate, checked on every call.
func (p *Proxy) prepare(ctx context.Context, c *call) *refusal {
	c.grant = c.cfg.Grant(c.run.Agent, c.conn())
	if c.grant == nil {
		return deny("agent %s has no grant", c.run.Agent)
	}
	snap, err := p.d.Snapshots.Subject(ctx, c.run.Subject.Kind, c.run.Subject)
	if err != nil {
		return deny("cannot read %s: %v", c.run.Subject, err)
	}
	c.snap, c.subject = snap, snap.CEL()
	if g := c.grant.Subjects; !g.IsZero() {
		ok, err := g.Bool(ctx, map[string]any{
			policy.VarSubject: c.subject, policy.VarMe: c.cfg.Owner, policy.VarConfig: c.cfg.Values(c.conn()),
		})
		if err != nil || !ok {
			return deny("%s is outside %s's grant (subjects: %s)", c.run.Subject, c.run.Agent, g.Source)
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

// refuse records the refusal and answers with it.
func (p *Proxy) refuse(ctx context.Context, w http.ResponseWriter, c *call, ref *refusal) {
	c.entry.Outcome, c.entry.Reason = core.AuditRefused, ref.reason
	p.record(ctx, c)
	writeJSON(w, ref.status, core.Refusal{Refused: ref.reason, Action: c.entry.Action})
}

// fail records a call that was allowed but did not go through, and answers.
func (p *Proxy) fail(ctx context.Context, w http.ResponseWriter, c *call, outcome core.AuditOutcome, ref *refusal) {
	c.entry.Outcome, c.entry.Reason = outcome, ref.reason
	p.record(ctx, c)
	writeJSON(w, ref.status, core.Refusal{Refused: ref.reason, Action: c.entry.Action})
}

// record appends the call's audit entry the first time and settles it after.
func (p *Proxy) record(ctx context.Context, c *call) {
	var err error
	if c.appended {
		err = p.d.Store.SettleAudit(ctx, &c.entry)
	} else {
		err = p.d.Store.AppendAudit(ctx, &c.entry)
		c.appended = err == nil
	}
	if err != nil {
		p.d.Log.Error("api-proxy: audit", "run", c.run.ID, "seq", c.entry.Seq, "err", err)
	}
}

// pending appends the call's entry as pending, before anything is sent, so a crash
// leaves a trace that Reconcile settles. It is the one audit write that must work.
func (p *Proxy) pending(ctx context.Context, c *call) error {
	c.entry.Outcome = core.AuditPending
	if err := p.d.Store.AppendAudit(ctx, &c.entry); err != nil {
		return err
	}
	c.appended = true
	return nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeResponse passes GitHub's answer on unchanged, with the headers an agent's
// client needs. Link URLs point back at the proxy, since agent pods cannot reach
// GitHub.
func writeResponse(w http.ResponseWriter, resp *core.Response) {
	for _, h := range []string{"Content-Type", "Link", "Location", "ETag", "X-RateLimit-Remaining", "X-RateLimit-Reset"} {
		v := resp.Header.Get(h)
		if v == "" {
			continue
		}
		if h == "Link" {
			v = strings.ReplaceAll(v, githubAPI, core.ProxyGitHubPrefix)
		}
		w.Header().Set(h, v)
	}
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

// githubAPI is the root GitHub's Link headers name.
const githubAPI = "https://api.github.com"
