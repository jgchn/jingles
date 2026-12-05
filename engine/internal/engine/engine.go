// Package engine is the generic watch and run loop (generic-agents.md Part 2). Each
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
	"time"

	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/github"
	"github.com/jgchn/jingles/engine/internal/store"
)

// GitHub is what the engine reads and writes on GitHub; *github.Client is one.
type GitHub interface {
	core.GitHub
	ListPRs(ctx context.Context, repo string) (*github.Listing, error)
	ListIssues(ctx context.Context, repo string) (*github.Listing, error)
	ListClosed(ctx context.Context, kind core.SubjectKind, repo string, since time.Time) (*github.Listing, error)
	Snapshot(ctx context.Context, kind core.SubjectKind, key core.SubjectKey, opts github.SnapshotOptions) (core.Snapshot, error)
	Recheck(kind core.SubjectKind, key core.SubjectKey)
	MarkedReviews(ctx context.Context, key core.SubjectKey) ([]github.Posted, error)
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

// Builtin is a built-in the engine drives: review delivery follows pending drafts
// each watch interval (Tick) and settles what a crash left at startup (Reconcile).
type Builtin interface {
	Tick(ctx context.Context) error
	Reconcile(ctx context.Context) error
}

// Deps is what the engine runs on. Config is a func because config.yaml reloads.
type Deps struct {
	Store    *store.Store
	GitHub   GitHub
	Launcher Launcher
	Agents   AgentSets
	Config   func() *config.Config
	// SyncMirror fetches a repo's mirror before a run that checks out code.
	SyncMirror func(ctx context.Context, repo string) error
	Gate       Gate    // nil: an agent with gate: never runs, with an alert
	Reviews    Builtin // review delivery; nil until it is wired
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

// Engine is the loop. Its methods are not safe for concurrent use: one goroutine
// runs Step.
type Engine struct {
	d         Deps
	lastWatch map[core.SubjectKind]time.Time
	lastPrune time.Time
	// lastReviews is when review delivery last ticked.
	lastReviews time.Time
	// watchedAt caches when each agent first watched each repo.
	watchedAt map[string]time.Time
	// launchFails are queued runs whose own launch failed, by run ID.
	launchFails map[int64]launchFail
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
	return &Engine{d: d, lastWatch: map[core.SubjectKind]time.Time{}, launchFails: map[int64]launchFail{}, watchedAt: map[string]time.Time{}}
}

// Tick is how often Run steps: runs start and finish within seconds, while each
// watch keeps its own every:.
const Tick = 5 * time.Second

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

// reviewsEvery is how often review delivery ticks: as often as the PR watch, since
// each tick reads GitHub for every draft; a minute without one.
func reviewsEvery(cfg *config.Config, set *agentfile.Set) time.Duration {
	if set != nil {
		if agents := watchAgents(cfg, set)[core.KindPR]; len(agents) > 0 {
			return watchEvery(agents)
		}
	}
	return time.Minute
}

// Step is one pass: watch the kinds that are due, finish ended runs, queue the
// retries that are due, start what may start, send pings that are due, and tick
// review delivery when due. A failure in one part is reported and never stops the
// others.
func (e *Engine) Step(ctx context.Context) {
	cfg := e.d.Config()
	name, set := e.d.Agents.Current()
	if set != nil {
		e.watch(ctx, cfg, pinned{name, set})
	}
	e.collect(ctx, cfg)
	e.retryFailed(ctx, cfg)
	e.startReady(ctx, cfg)
	e.flushPings(ctx, cfg)
	if e.d.Reviews != nil && e.now().Sub(e.lastReviews) >= reviewsEvery(cfg, set) {
		e.lastReviews = e.now()
		if err := e.d.Reviews.Tick(ctx); err != nil {
			e.alert(ctx, "review_delivery", "Review delivery failed: "+err.Error(), nil)
		}
	}
	if e.now().Sub(e.lastPrune) >= PruneEvery {
		e.prune(ctx, cfg)
	}
}

// Start is the startup reconcile, before the first Step: api-proxy settles calls a
// crash left unknown, the built-ins settle their own work, running runs a crash
// left are finished when their Job ended or is gone, ends a crash cut short are
// carried out, and stale agents ConfigMaps are pruned (and retention runs if a day
// has passed).
func (e *Engine) Start(ctx context.Context) error {
	cfg := e.d.Config()
	if e.d.ReconcileProxy != nil {
		if err := e.d.ReconcileProxy(ctx); err != nil {
			e.alert(ctx, "reconcile", "Settling api-proxy calls at startup failed: "+err.Error(), nil)
		}
	}
	if e.d.Reviews != nil {
		if err := e.d.Reviews.Reconcile(ctx); err != nil {
			e.alert(ctx, "reconcile", "Reconciling review delivery at startup failed: "+err.Error(), nil)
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
		var k core.SubjectKind
		if snap, err := e.subject(ctx, *key); err == nil {
			k = snap.Kind()
		}
		a.URL = subjectURL(*key, k)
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
