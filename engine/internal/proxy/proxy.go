// Package proxy is api-proxy's front half, the part the core keeps: it alone
// holds Jingles' tokens' callers to account. A run's pod calls it with its per-run
// token at /<connection>/<rest>. The front half finds the run, routes the call to
// that connection's adapter API with the agent's grant for that connection only,
// enforces per-run counts, and writes the audit log: every call is audited, and a
// call that may change something is on record as pending before it is sent. It
// knows nothing of any adapter's calls; the adapter classifies them.
package proxy

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/store"
)

// Deps is what the proxy runs on. Config and AgentSets are funcs because both
// reload while the proxy runs.
type Deps struct {
	Store  *store.Store
	Config func() *config.Config
	// API is connection conn's adapter API.
	API func(ctx context.Context, conn string) (adapter.API, error)
	// AgentSets returns the agents ConfigMap a run pinned, by name.
	AgentSets func(configMap string) (*agentfile.Set, error)
	Clock     core.Clock
	Log       *slog.Logger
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
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Proxy{d: d, locks: map[int64]*runLock{}}
}

// HashToken is core.HashToken, for api-proxy's callers.
func HashToken(token string) string { return core.HashToken(token) }

// maxBody caps what an agent may send: reviews with many comments fit easily.
const maxBody = 1 << 20

// lockRun serializes one run's counted calls, so two concurrent calls cannot both
// pass a count before either is recorded.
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
func carriesToken(r *http.Request, body []byte, token string) bool {
	texts := []string{r.URL.RawPath, r.URL.Path, r.URL.RawQuery, string(body)}
	if q, err := url.QueryUnescape(r.URL.RawQuery); err == nil {
		texts = append(texts, q)
	}
	if v, err := rpc.DecodeJSON(body); err == nil {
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
			return true
		}
	}
	return false
}

// ServeHTTP routes the contract's paths: ProxyStatePath, and
// /<connection>/<rest> for everything else.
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
	defer c.release()
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	r.Body = io.NopCloser(bytes.NewReader(body))
	switch {
	case err != nil:
		p.refuse(ctx, w, c, &refusal{status: http.StatusBadRequest, reason: "cannot read the request"})
		return
	case carriesToken(r, body, token):
		c.entry.Path = "" // it holds the token
		p.refuse(ctx, w, c, deny("the request carries this run's own token, which is never sent on"))
		return
	}
	if !run.Status.Active() {
		p.refuse(ctx, w, c, deny("run %d is %s, not active", run.ID, run.Status))
		return
	}
	switch path := r.URL.Path; path {
	case core.ProxyStatePath:
		p.serveState(ctx, w, r, c)
	default:
		conn, rest, _ := strings.Cut(strings.TrimPrefix(path, "/"), "/")
		p.serveAPI(ctx, w, r, c, conn, "/"+rest, body)
	}
}

// serveAPI hands a call to connection conn's adapter, with the agent's grant on
// conn alone, and records what became of it.
func (p *Proxy) serveAPI(ctx context.Context, w http.ResponseWriter, r *http.Request, c *call, conn, rest string, body []byte) {
	c.conn = conn
	switch {
	case !core.ValidOrigin(conn):
		// Not quoted: it is the agent's value, not a name config.yaml could have.
		p.refuse(ctx, w, c, &refusal{status: http.StatusNotFound, reason: "api-proxy serves /<connection>/..., and the path names no connection"})
		return
	case c.cfg.Connections[conn] == nil && !engadapter.Builtin(conn):
		p.refuse(ctx, w, c, &refusal{status: http.StatusNotFound, reason: "api-proxy serves no connection " + conn})
		return
	}
	if c.cfg.Grant(c.run.Agent, conn) == nil {
		p.refuse(ctx, w, c, deny("agent %s has no grant on %s", c.run.Agent, conn))
		return
	}
	api, err := p.d.API(ctx, conn)
	if err != nil {
		p.d.Log.Error("api-proxy: opening a connection", "conn", conn, "err", err)
		// An adapter that is down, or a connection that is off, is back later:
		// the agent may try again.
		status := http.StatusBadGateway
		if engadapter.Unavailable(err) {
			status = http.StatusServiceUnavailable
		}
		p.refuse(ctx, w, c, &refusal{status: status, reason: fmt.Sprintf("connection %s is not available", conn)})
		return
	}
	var raw string
	if r.URL.RawPath != "" {
		// The escaped form of rest, so the adapter can refuse escapes.
		_, raw, _ = strings.Cut(strings.TrimPrefix(r.URL.RawPath, "/"), "/")
		raw = "/" + raw
	}
	c.grant = c.cfg.AdapterGrant(c.run.Agent, conn)
	header := r.Header.Clone()
	header.Del(core.RunTokenHeader) // the run's token stays here
	resp, err := api.Handle(ctx, adapter.Call{
		Run: c.run, Method: r.Method, Path: rest, RawPath: raw, RawQuery: r.URL.RawQuery,
		Header: header, Body: body, Log: c,
	}, c.grant)
	if resp.Action != "" {
		c.entry.Action = resp.Action
	}
	if err != nil {
		// Handle's contract: the outcome is unknown, for Settle at startup.
		c.entry.Outcome, c.entry.Reason = core.AuditUnknown, err.Error()
		p.record(ctx, c)
		writeJSON(w, http.StatusBadGateway, core.Refusal{Refused: c.entry.Reason, Action: c.entry.Action})
		return
	}
	if c.entry.Outcome == "" || c.entry.Outcome == core.AuditPending {
		// An adapter that answers without an outcome may have sent the call.
		c.entry.Outcome, c.entry.Reason = core.AuditUnknown, "the adapter answered without an outcome"
	}
	p.record(ctx, c)
	for k, vs := range resp.Header {
		w.Header()[k] = vs
	}
	w.WriteHeader(resp.Status)
	_, _ = w.Write(resp.Body)
}

// call is one request's state as it goes through the proxy, and its audit entry.
// It is the adapter's adapter.Ledger.
type call struct {
	p        *Proxy
	run      *core.Run
	cfg      *config.Config
	conn     string
	grant    adapter.Grant
	entry    core.AuditEntry
	appended bool
	unlock   func() // the run's lock, once Count took it
}

var _ adapter.Ledger = (*call)(nil)

func (p *Proxy) newCall(run *core.Run, r *http.Request) *call {
	path := r.URL.Path
	if r.URL.RawQuery != "" {
		path += "?" + r.URL.RawQuery
	}
	return &call{
		p: p, run: run, cfg: p.d.Config(),
		entry: core.AuditEntry{
			RunID: run.ID, At: p.d.Clock.Now(), Agent: run.Agent, Subject: run.Subject,
			Method: r.Method, Path: path,
		},
	}
}

func (c *call) release() {
	if c.unlock != nil {
		c.unlock()
		c.unlock = nil
	}
}

func (c *call) Entry() *core.AuditEntry { return &c.entry }

// Count is the run's count of the entry's action against the grant's max. The
// audit log is the count, so a restart does not reset it.
func (c *call) Count(ctx context.Context) error {
	max := 0
	for _, es := range [][]adapter.Act{c.grant.Act, c.grant.Read} {
		for _, e := range es {
			if e.Action == c.entry.Action {
				max = e.Max
			}
		}
	}
	if max == 0 {
		return nil
	}
	if c.unlock == nil {
		c.unlock = c.p.lockRun(c.run.ID)
	}
	entries, err := c.p.d.Store.RunAudit(ctx, c.run.ID)
	if err != nil {
		return fmt.Errorf("cannot count this run's calls: %v", err)
	}
	used := 0
	for _, e := range entries {
		if e.Action == c.entry.Action && (e.Outcome == core.AuditOK || e.Outcome == core.AuditPending || e.Outcome == core.AuditUnknown) {
			used++
		}
	}
	if used >= max {
		return fmt.Errorf("%s may succeed %d times per run, and has", c.entry.Action, max)
	}
	return nil
}

// Pending appends the call's entry as pending, before anything is sent, so a
// crash leaves a trace that Reconcile settles. It is the one audit write that
// must work.
func (c *call) Pending(ctx context.Context) error {
	c.entry.Outcome = core.AuditPending
	if err := c.p.d.Store.AppendAudit(ctx, &c.entry); err != nil {
		c.p.d.Log.Error("api-proxy: audit", "run", c.run.ID, "err", err)
		return err
	}
	c.appended = true
	return nil
}

func (c *call) Update(ctx context.Context) error {
	if !c.appended {
		return errors.New("the call is not on record yet")
	}
	return c.p.d.Store.SettleAudit(ctx, &c.entry)
}

// Settle settles an earlier entry of the run on this call's connection, so an
// adapter cannot rewrite another connection's audit log.
func (c *call) Settle(ctx context.Context, e *core.AuditEntry) error {
	es, err := c.p.d.Store.RunAudit(ctx, e.RunID)
	if err != nil {
		return err
	}
	for _, o := range es {
		if o.Seq == e.Seq && entryConn(o) == c.conn {
			return c.p.d.Store.SettleAudit(ctx, e)
		}
	}
	return fmt.Errorf("audit entry %d/%d: %w", e.RunID, e.Seq, adapter.ErrNotFound)
}

// refusal is a no, with the status the agent gets.
type refusal struct {
	status int
	reason string
}

func deny(format string, args ...any) *refusal {
	return &refusal{status: http.StatusForbidden, reason: fmt.Sprintf(format, args...)}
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

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Reconcile hands each connection's calls that a crash or restart left pending
// or unknown to its adapter's Settle, and records those it settled; run it once
// at startup, before serving. Entries of a connection that cannot be opened now
// stay as they are, for the next startup.
func (p *Proxy) Reconcile(ctx context.Context) error {
	entries, err := p.d.Store.UnsettledAudit(ctx)
	if err != nil {
		return err
	}
	byConn := map[string][]*core.AuditEntry{}
	var conns []string
	for _, e := range entries {
		conn := entryConn(e)
		if byConn[conn] == nil {
			conns = append(conns, conn)
		}
		byConn[conn] = append(byConn[conn], e)
	}
	var errs []error
	for _, conn := range conns {
		group := byConn[conn]
		before := make([]core.AuditEntry, len(group))
		for i, e := range group {
			before[i] = *e
		}
		api, err := p.d.API(ctx, conn)
		if err != nil {
			errs = append(errs, fmt.Errorf("connection %s: %w", conn, err))
			continue
		}
		if err := api.Settle(ctx, group); err != nil {
			errs = append(errs, fmt.Errorf("connection %s: %w", conn, err))
		}
		for i, e := range group {
			if *e == before[i] {
				continue
			}
			if err := p.d.Store.SettleAudit(ctx, e); err != nil {
				errs = append(errs, fmt.Errorf("run %d call %d: %w", e.RunID, e.Seq, err))
			}
		}
	}
	return errors.Join(errs...)
}

// legacyPushPath is where pushes were asked for before /<connection>/push.
const legacyPushPath = "/builtin/push"

// entryConn is the connection an audited call went to: the first segment of its
// path, or for a push audited before pushes moved under it, the run's subject's.
func entryConn(e *core.AuditEntry) string {
	if e.Path == legacyPushPath || strings.HasPrefix(e.Path, legacyPushPath+"?") {
		return e.Subject.Origin
	}
	conn, _, _ := strings.Cut(strings.TrimPrefix(e.Path, "/"), "/")
	return conn
}
