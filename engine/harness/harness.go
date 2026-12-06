// Package harness runs adapters behind the engine's real pieces, for tests
// outside the engine module: an adapter's own engine tests
// (adapters/<name>/enginetest) and the cross-adapter ones. config.yaml and
// the agent files load with the given adapters; each connection's adapter
// runs on loopback through serve, reached over the RPC as the controller
// reaches a pod; the store is real, the Hosts and api-proxy are the
// controller's, and the engine loop runs on a fake launcher and clock. It
// names no adapter, and the controller links none of it.
package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/alert"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/engine"
	"github.com/jgchn/jingles/engine/internal/host"
	"github.com/jgchn/jingles/engine/internal/k8s"
	"github.com/jgchn/jingles/engine/internal/proxy"
	"github.com/jgchn/jingles/engine/internal/store"
)

// T0 is the default start of the fake clock: 10:00 in New York, outside the
// default quiet hours.
var T0 = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

// DefaultAgentSet is the agents ConfigMap the agent files load as, unless
// Options.AgentSet names another.
const DefaultAgentSet = "jingles-agents-1"

// Options are what a Harness runs.
type Options struct {
	// Infos are the adapters the connections run on.
	Infos []adapter.Info
	// Open opens connection c of adapter adp over the test's fakes; nil opens
	// each with its Info.Open. A built-in always opens with its own.
	Open func(ctx context.Context, adp string, c adapter.Connection) (any, error)
	// Secrets are connection conn's secrets each time it opens; nil opens it
	// with none.
	Secrets func(conn string) (map[string][]byte, error)
	// ConfigYAML is config.yaml. Its cluster.data_dir is always DataDir.
	ConfigYAML string
	// Files are the agent files, by name; a missing CLAUDE.md or cluster
	// prompt is a one-line one. They load as AgentSet.
	Files map[string]string
	// AgentSet names the agents ConfigMap Files load as; "" is
	// DefaultAgentSet.
	AgentSet string
	// Now starts the fake clock; zero is T0.
	Now time.Time
	// Clock is the fake clock, for fakes made before New; nil is a new one
	// at Now.
	Clock *core.FakeClock
	// Verifier and Judge are the Hosts'; nil gives none.
	Verifier adapter.Verifier
	Judge    interface {
		Judge(ctx context.Context, criteria string, input []string) (bool, error)
	}
	// Reads are the Host reads connection conn's adapter gets beyond its own
	// data; nil is what each adapter reported (Info.HostReads), as the
	// controller grants them.
	Reads func(conn string) []string
	// Unchecked has api-proxy and the Hosts read config.yaml as it parsed, not
	// as its adapters checked it: for what api-proxy refuses on its own though
	// config.yaml would refuse it at load (such a grant drops its agent once
	// checked).
	Unchecked bool
	// Launcher, when set, launches the engine's runs in place of the
	// Harness's Launcher, which then sees none: for a test that runs each
	// run's pod itself.
	Launcher PodLauncher
	// Notify sends the engine's alerts and pings to config.yaml's alerts
	// connection, as the controller does, in place of Alerts and Pings.
	Notify bool
}

// PodLauncher launches the engine's runs and follows their Jobs, as the
// controller's Kubernetes launcher does.
type PodLauncher = engine.Launcher

// Harness is the engine's pieces around a test's adapters. Its fakes are
// exported for the test to drive and read; it is not safe for concurrent
// use, as the engine loop is not.
type Harness struct {
	T        testing.TB
	Ctx      context.Context
	Clock    *core.FakeClock
	Launcher *Launcher
	Agents   *AgentSets
	Alerts   *Sink // the engine's problems
	Pings    *Sink // the end states' pings
	Gate     *Gate

	dataDir string
	raw     *config.Config
	st      *store.Store
	hosts   *host.Hosts
	ads     *localtest.Adapters
	deps    engine.Deps
	e       *engine.Engine
	px      *proxy.Proxy
	pdeps   proxy.Deps
	tokens  int
}

// New starts o's adapters behind a real store, Hosts, api-proxy, and engine
// in a temp dir. Every connection's adapter has reported once it returns; the
// agent files must load with no problems.
func New(t testing.TB, o Options) *Harness {
	t.Helper()
	now := o.Now
	if now.IsZero() {
		now = T0
	}
	clock := o.Clock
	if clock == nil {
		clock = core.NewFakeClock(now)
	}
	h := &Harness{
		T: t, Ctx: context.Background(), Clock: clock,
		Launcher: NewLauncher(), Alerts: &Sink{}, Pings: &Sink{}, Gate: &Gate{Yes: true},
		dataDir: t.TempDir(),
	}
	if err := h.SetConfig(o.ConfigYAML); err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(h.Ctx, filepath.Join(h.dataDir, "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h.st = st
	// What api-proxy and the Hosts read.
	cfg := h.Config
	if o.Unchecked {
		cfg = h.Raw
	}
	reads := o.Reads
	if reads == nil {
		reads = func(conn string) []string { return host.RegistryReads(h.ads.Registry, h.Config)(conn) }
	}
	hd := host.Deps{
		Store: st, Config: cfg, Verifier: o.Verifier, DataDir: h.dataDir, Reads: reads,
		AgentSets: func(name string) (*agentfile.Set, error) {
			if set, ok := h.Agents.Lookup(name); ok {
				return set, nil
			}
			return nil, fmt.Errorf("no ConfigMap %s", name)
		},
	}
	if o.Judge != nil {
		hd.Judge = o.Judge
	}
	h.hosts = host.New(hd)
	// Each connection's adapter runs as its pod would.
	h.ads = localtest.New(t, func() *config.Config { return h.raw }, &loopback.Adapters{
		Infos: o.Infos, Open: o.Open, Secrets: o.Secrets,
		Host: func(conn string) adapter.Host { return h.hosts.For(conn) },
	}, h.hosts.Connection)
	st.Schemas = h.ads.Registry.Schema

	files := map[string]string{agentfile.ClaudeMD: "Shared.", agentfile.ClusterPrompt: "Cluster."}
	for k, v := range o.Files {
		files[k] = v
	}
	set, err := agentfile.Load(files, h.ads.Registry)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Problems) > 0 {
		t.Fatalf("agent problems: %v", set.Problems)
	}
	name := o.AgentSet
	if name == "" {
		name = DefaultAgentSet
	}
	h.Agents = &AgentSets{Name: name, Sets: map[string]*agentfile.Set{name: set}}

	h.pdeps = proxy.Deps{
		Store: st, Config: cfg, Clock: h.Clock, Log: discard,
		AgentSets: hd.AgentSets,
		API: func(ctx context.Context, conn string) (adapter.API, error) {
			hd, err := h.ads.Conns.Handle(ctx, conn)
			if err != nil {
				return nil, err
			}
			api, ok := adapter.As[adapter.API](hd)
			if !ok {
				return nil, fmt.Errorf("connection %s takes no calls", conn)
			}
			return api, nil
		},
	}
	h.px = proxy.New(h.pdeps)
	h.deps = engine.Deps{
		Store: st, Launcher: h.Launcher, Agents: h.Agents,
		Sources: h.ads.Conns, Registry: h.ads.Registry, Config: h.Config,
		Gate: h.Gate, Alerts: h.Alerts, Pings: h.Pings, Clock: h.Clock, Log: discard,
	}
	if o.Launcher != nil {
		h.deps.Launcher = o.Launcher
	}
	if o.Notify {
		sink := &alert.Sink{Config: h.Config, Notifier: h.ads.Conns.Notifier, Log: discard}
		h.deps.Alerts, h.deps.Pings = sink, sink
	}
	h.e = engine.New(h.deps)
	return h
}

var discard = slog.New(slog.NewTextHandler(io.Discard, nil))

// DataDir is the controller's data dir, config.yaml's cluster.data_dir.
func (h *Harness) DataDir() string { return h.dataDir }

// ConnDataDir is connection conn's own directory under DataDir.
func (h *Harness) ConnDataDir(conn string) string { return host.DataDir(h.dataDir, conn) }

// Config is config.yaml as its adapters checked it now.
func (h *Harness) Config() *Config { return h.ads.Config() }

// Raw is config.yaml as it parsed. A test may change it at any time: the next
// Config checks the change, and Discover has a changed connection's adapter
// report again.
func (h *Harness) Raw() *Config { return h.raw }

// SetConfig replaces config.yaml with text, as a reload does. Call Discover
// after it once New has returned.
func (h *Harness) SetConfig(text string) error {
	cfg, err := config.Parse([]byte(text))
	if err != nil {
		return err
	}
	cfg.Cluster.DataDir = h.dataDir
	h.raw = cfg
	return nil
}

// Discover has every connection's adapter report again, as the engine's next
// step does after a reload.
func (h *Harness) Discover() {
	for _, ev := range h.ads.Conns.Discover(h.Ctx) {
		if ev.Err != nil {
			h.T.Logf("connection %s: %v", ev.Conn, ev.Err)
		}
	}
}

// SetDown takes connection conn's adapter down, or brings it back: while it
// is down, every call to it fails as one to a pod that is gone.
func (h *Harness) SetDown(conn string, down bool) { h.ads.SetDown(conn, down) }

// Handle is connection conn's adapter, as the engine reaches it.
func (h *Harness) Handle(conn string) (any, error) { return h.ads.Conns.Handle(h.Ctx, conn) }

// Registry is what the adapters reported, which the agent files load with.
func (h *Harness) Registry() *Registry { return h.ads.Registry }

// Engine loop.

// Step runs one engine pass a minute after the last, so every watch is due.
func (h *Harness) Step() {
	h.Clock.Advance(time.Minute)
	h.e.Step(h.Ctx)
}

// StepNow runs one engine pass without moving the clock.
func (h *Harness) StepNow() { h.e.Step(h.Ctx) }

// Advance moves the clock d ahead.
func (h *Harness) Advance(d time.Duration) { h.Clock.Advance(d) }

// At moves the clock to the start plus d and steps.
func (h *Harness) At(start time.Time, d time.Duration) {
	h.Clock.Advance(start.Add(d).Sub(h.Clock.Now()))
	h.e.Step(h.Ctx)
}

// Restart is a new engine process on the same store and fakes; Start is
// not called.
func (h *Harness) Restart() { h.e = engine.New(h.deps) }

// Start is the engine's startup pass: it adopts or fails the runs a previous
// process left.
func (h *Harness) Start() error { return h.e.Start(h.Ctx) }

// Launched are the specs of every run launched, oldest first.
func (h *Harness) Launched() []core.LaunchSpec { return h.Launcher.Launched }

// WriteResult writes run id's result file, as its pod does.
func (h *Harness) WriteResult(id int64, res core.RunResult) {
	h.T.Helper()
	dir := k8s.RunDir(h.dataDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.T.Fatal(err)
	}
	b, err := json.Marshal(res)
	if err != nil {
		h.T.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, core.ResultFile), b, 0o644); err != nil {
		h.T.Fatal(err)
	}
}

// RunDir is run id's directory under DataDir, which its pod writes.
func (h *Harness) RunDir(id int64) string { return k8s.RunDir(h.dataDir, id) }

// Finish ends run id with res: it writes the result, has its Job succeed,
// and steps without moving the clock, so the engine collects it. It returns
// the run as stored after.
func (h *Harness) Finish(id int64, res core.RunResult) *core.Run {
	h.T.Helper()
	h.WriteResult(id, res)
	h.Launcher.Phases[id] = core.JobSucceeded
	h.e.Step(h.Ctx)
	r, err := h.st.GetRun(h.Ctx, id)
	if err != nil {
		h.T.Fatal(err)
	}
	return r
}

// api-proxy.

// Proxy is api-proxy, as a run pod reaches it.
func (h *Harness) Proxy() http.Handler { return h.px }

// RestartProxy is a new api-proxy process on the same store and fakes: it
// keeps nothing in memory.
func (h *Harness) RestartProxy() { h.px = proxy.New(h.pdeps) }

// ReconcileProxy is api-proxy's startup pass: it settles the audit entries a
// previous process left pending.
func (h *Harness) ReconcileProxy() error { return h.px.Reconcile(h.Ctx) }

// The audit actions api-proxy records for a script agent's state calls.
const (
	ActionStateRead  = proxy.ActionStateRead
	ActionStateWrite = proxy.ActionStateWrite
)

// NewRun stores r as a running run and returns its token. Empty fields get
// defaults: status running, the current agent set, now.
func (h *Harness) NewRun(r *core.Run) string {
	h.T.Helper()
	h.tokens++
	token := fmt.Sprintf("token-%s-%d", r.Agent, h.tokens)
	r.TokenHash = core.HashToken(token)
	if r.Status == "" {
		r.Status = core.RunRunning
	}
	if r.AgentsConfigMap == "" {
		r.AgentsConfigMap = h.Agents.Name
	}
	if r.CreatedAt.IsZero() {
		r.CreatedAt = h.Clock.Now()
	}
	if err := h.st.CreateRun(h.Ctx, r); err != nil {
		h.T.Fatal(err)
	}
	return token
}

// Do sends one request to api-proxy with token as the run's; "" sends none.
func (h *Harness) Do(token, method, path string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	if token != "" {
		req.Header.Set(core.RunTokenHeader, "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.px.ServeHTTP(w, req)
	return w
}
