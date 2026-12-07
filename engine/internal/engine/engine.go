// Package engine is the generic watch and run loop. Each
// cycle it lists the watched repos, snapshots what changed (and what is held), and
// for every agent with a grant evaluates the agent file's triggers, first sight,
// hold, and gate, then queues runs. It starts queued runs under the shared policy
// (one active run per subject, the global cap, pause, the timeout), and maps how
// each run ended through the agent's ends: to the next agent or a ping. It knows
// nothing about any particular agent: everything agent-specific is in the agent
// files and grants.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/store"
)

// Connections reaches connections' adapters and opens their handles;
// internal/adapter's *Connections is one. The engine finds a connection's other
// capabilities (Workspace, Upkeep, EndActor, ...) by asking its handle with
// adapter.As.
type Connections interface {
	// Discover asks every connection's adapter what it is, and reports what
	// changed.
	Discover(ctx context.Context) []engadapter.Event
	// Available is nil while conn's adapter answers.
	Available(conn string) error
	Source(ctx context.Context, conn string) (adapter.Source, error)
	Handle(ctx context.Context, conn string) (any, error)
}

// Launcher starts and ends run pods; *k8s.Launcher is one.
type Launcher interface {
	core.Launcher
	Cleanup(ctx context.Context, run core.Run) error
	AgentJobs(ctx context.Context) (map[int64]core.JobPhase, error)
	Reconcile(ctx context.Context, active map[int64]core.SubjectKey) error
}

// AgentSets are the agents ConfigMaps; *k8s.AgentSets is one.
type AgentSets interface {
	Current() (string, *agentfile.Set)
	Lookup(name string) (*agentfile.Set, bool)
	Prune(ctx context.Context, kept int, pinned func(context.Context) (map[string]bool, error)) ([]string, error)
}

// Gate is one LLM call deciding whether a subject needs an agent; *llm.Client is one.
type Gate interface {
	Gate(ctx context.Context, criteria string, subject map[string]any) (bool, error)
}

// Deps is what the engine runs on. Config is a func because config.yaml reloads.
type Deps struct {
	Store *store.Store
	// Sources are the connections config.yaml names: what the watch polls, and
	// whatever else each one's adapter provides.
	Sources Connections
	// Registry is what the adapters reported of themselves, which Sources'
	// Discover fills.
	Registry *engadapter.Registry
	// Recheck checks config.yaml's connections and the agent files again after
	// an adapter reported something new, before the engine acts on it; nil
	// checks nothing.
	Recheck  func(ctx context.Context)
	Launcher Launcher
	Agents   AgentSets
	Config   func() *config.Config
	Gate     Gate // nil: an agent with gate: never runs, with an alert
	// ReconcileProxy is api-proxy's startup Reconcile; nil skips it.
	ReconcileProxy func(ctx context.Context) error
	// Alerts get engine problems (rate limited by the caller); Pings get end
	// states' pings, once per version and outside quiet hours.
	Alerts core.AlertSink
	Pings  core.AlertSink
	Clock  core.Clock
	Log    *slog.Logger
	// NewToken mints a per-run token; nil means 32 random bytes in hex.
	NewToken func() (string, error)
}

// Engine is the loop. Its methods, but WatchStalls, are not safe for concurrent
// use: one goroutine runs Step.
type Engine struct {
	d         Deps
	lastWatch map[watchKey]time.Time
	// refresh are the subjects each watch looks at again on its next Poll, since
	// storing or evaluating their last change failed, or a run on them ended.
	refresh   map[watchKey][]core.SubjectKey
	lastPrune time.Time
	// lastUpkeep is when each connection's Upkeep last ticked.
	lastUpkeep map[string]time.Time
	// watchedAt caches when each agent first watched each repo.
	watchedAt map[string]time.Time
	// launchFails are queued runs whose own launch failed, by run ID.
	launchFails map[int64]launchFail
	// migrated are the connections whose stored snapshots are all in the wire
	// form (migrateSnapshots).
	migrated map[string]bool
	// ready are the connections whose adapter answers and that have been
	// connected (connect): only their sources are polled and their runs start.
	ready map[string]bool
	// pollTimeout bounds each watch's Poll: PollTimeout, shorter in tests.
	pollTimeout time.Duration
	// inFlight is the Step running, nil between Steps; WatchStalls reads it.
	inFlight atomic.Pointer[step]
}

// New returns an engine over d.
func New(d Deps) *Engine {
	if d.Clock == nil {
		d.Clock = core.SystemClock{}
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	if d.NewToken == nil {
		d.NewToken = randomToken
	}
	return &Engine{d: d, lastWatch: map[watchKey]time.Time{}, refresh: map[watchKey][]core.SubjectKey{}, launchFails: map[int64]launchFail{}, migrated: map[string]bool{}, ready: map[string]bool{}, lastUpkeep: map[string]time.Time{}, watchedAt: map[string]time.Time{}, pollTimeout: PollTimeout}
}

// Tick is how often Run steps: runs start and finish within seconds, while each
// watch keeps its own every:.
const Tick = 5 * time.Second

// EnvTick, a duration such as 1s, is how often the controller steps instead of
// Tick. The kind end-to-end job sets it, so its checks do not wait on the loop.
const EnvTick = "JINGLES_TICK"

// PruneEvery is how often old agents ConfigMaps are pruned and the daily
// retention pass is checked for.
const PruneEvery = time.Hour

// KVPaused, when "true" or "1", stops new runs from starting; queued runs wait.
// config.yaml's paused: does the same.
const KVPaused = "paused"

// Run steps every interval until ctx ends.
func (e *Engine) Run(ctx context.Context, interval time.Duration) error {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		e.Step(ctx)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
		}
	}
}

// upkeepEvery is how often a connection's Upkeep ticks: as often as its fastest
// watch, since a tick may read the origin again (an adapter's delivery of each
// draft it holds); a minute without one.
func (e *Engine) upkeepEvery(cfg *config.Config, set *agentfile.Set, conn string) time.Duration {
	every := time.Duration(0)
	if set != nil {
		for _, w := range e.watches(cfg, set) {
			if w.key.conn == conn && (every == 0 || watchEvery(w.agents) < every) {
				every = watchEvery(w.agents)
			}
		}
	}
	if every == 0 {
		return time.Minute
	}
	return every
}

// Step is one pass: hear from the adapters, watch the kinds that are due, finish
// ended runs, queue the retries that are due, start what may start, carry out
// the ends that waited for an adapter, send pings that are due, and tick each
// connection's Upkeep when due. A failure in one part is reported and never
// stops the others.
func (e *Engine) Step(ctx context.Context) {
	e.inFlight.Store(e.newStep())
	defer e.inFlight.Store(nil)
	e.discover(ctx)
	cfg := e.d.Config()
	name, set := e.d.Agents.Current()
	if set != nil {
		e.watch(ctx, cfg, pinned{name, set})
	}
	e.collect(ctx, cfg)
	e.retryFailed(ctx, cfg)
	e.startReady(ctx, cfg)
	e.applyWaitingEnds(ctx, cfg)
	e.flushPings(ctx, cfg)
	for _, conn := range slices.Sorted(maps.Keys(cfg.Connections)) {
		if !e.ready[conn] || e.now().Sub(e.lastUpkeep[conn]) < e.upkeepEvery(cfg, set, conn) {
			continue
		}
		e.lastUpkeep[conn] = e.now()
		if u := e.upkeep(ctx, conn); u != nil {
			e.pollAlerts(ctx, conn, u.Tick(ctx))
		}
	}
	if e.now().Sub(e.lastPrune) >= PruneEvery {
		e.prune(ctx, cfg)
	}
}

// Start is the startup reconcile, before the first Step: the adapters are
// asked what they are, and each that answers is connected (its snapshots stored
// in the old form migrated, its Upkeep's own work settled); api-proxy settles
// calls a crash left unknown; running runs a crash left are finished when their
// Job ended or is gone, ends a crash cut short are carried out, and stale agents
// ConfigMaps are pruned (and retention runs if a day has passed). A connection
// whose adapter is not up yet is connected by the Step that finds it up.
func (e *Engine) Start(ctx context.Context) error {
	e.discover(ctx)
	cfg := e.d.Config()
	if e.d.ReconcileProxy != nil {
		if err := e.d.ReconcileProxy(ctx); err != nil {
			e.alert(ctx, "reconcile", "Settling api-proxy calls at startup failed: "+err.Error(), nil)
		}
	}
	jobs, err := e.d.Launcher.AgentJobs(ctx)
	if err != nil {
		return fmt.Errorf("listing agent Jobs: %w", err)
	}
	runs, err := e.d.Store.ActiveRuns(ctx)
	if err != nil {
		return err
	}
	// A queued run whose Job exists was launched just before a crash. It stays
	// queued: its next launch adopts the Job and writes the token api-proxy knows.
	for _, r := range runs {
		phase, hasJob := jobs[r.ID]
		switch {
		case r.Status == core.RunRunning && !hasJob:
			e.finish(ctx, cfg, r, core.JobMissing, "")
		case r.Status == core.RunRunning && (phase == core.JobSucceeded || phase == core.JobFailed):
			e.finish(ctx, cfg, r, phase, "")
		}
	}
	if err := e.applyMissedEnds(ctx, cfg); err != nil {
		return err
	}
	active := map[int64]core.SubjectKey{}
	if runs, err = e.d.Store.ActiveRuns(ctx); err != nil {
		return err
	}
	for _, r := range runs {
		active[r.ID] = r.Subject
	}
	if err := e.d.Launcher.Reconcile(ctx, active); err != nil {
		e.alert(ctx, "reconcile", "Cleaning up after a restart failed: "+err.Error(), nil)
	}
	e.prune(ctx, cfg)
	return nil
}

func (e *Engine) prune(ctx context.Context, cfg *config.Config) {
	e.lastPrune = e.now()
	deleted, err := e.d.Agents.Prune(ctx, cfg.Cluster.AgentsKept, e.d.Store.PinnedConfigMaps)
	if err != nil {
		e.d.Log.Warn("pruning agents ConfigMaps", "err", err)
	}
	if len(deleted) > 0 {
		e.d.Log.Info("pruned agents ConfigMaps", "deleted", deleted)
	}
	e.retain(ctx, cfg)
}

// upkeep is conn's Upkeep; nil when its adapter has none or it does not open
// (which its watch reports).
func (e *Engine) upkeep(ctx context.Context, conn string) adapter.Upkeep {
	h, err := e.d.Sources.Handle(ctx, conn)
	if err != nil {
		e.d.Log.Warn("opening a connection for upkeep", "connection", conn, "err", err)
		return nil
	}
	u, _ := adapter.As[adapter.Upkeep](h)
	return u
}

func (e *Engine) now() time.Time { return e.d.Clock.Now() }

func (e *Engine) paused(ctx context.Context, cfg *config.Config) bool {
	if cfg.Paused {
		return true
	}
	v, err := e.d.Store.GetKV(ctx, KVPaused)
	return err == nil && (v == "true" || v == "1")
}

// alert reports an engine problem. Alerts are best effort: a sink failure is
// logged, never returned.
func (e *Engine) alert(ctx context.Context, kind, text string, key *core.SubjectKey) {
	e.d.Log.Warn("alert", "kind", kind, "text", text)
	if e.d.Alerts == nil {
		return
	}
	a := core.Alert{Kind: kind, Subject: key, Text: text}
	if key != nil {
		if snap, err := e.subject(ctx, *key); err == nil {
			a.URL = snap.URL()
		}
	}
	if err := e.d.Alerts.Send(ctx, a); err != nil {
		e.d.Log.Error("sending an alert", "kind", kind, "err", err)
	}
}

// pinned is an agents ConfigMap and its set: runs queued from it pin its name.
type pinned struct {
	name string
	set  *agentfile.Set
}

// set is the agent set a run pinned, or the current one when that is gone.
func (e *Engine) setFor(r *core.Run) pinned {
	if s, ok := e.d.Agents.Lookup(r.AgentsConfigMap); ok {
		return pinned{r.AgentsConfigMap, s}
	}
	name, s := e.d.Agents.Current()
	return pinned{name, s}
}

var errNoSnapshot = errors.New("no snapshot of the subject yet")

// subject is the stored snapshot of a subject.
func (e *Engine) subject(ctx context.Context, key core.SubjectKey) (core.Snapshot, error) {
	snap, err := e.d.Store.GetSubject(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return nil, errNoSnapshot
	}
	return snap, err
}
