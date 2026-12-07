package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/k8s"
	"github.com/jgchn/jingles/engine/internal/store"
)

const (
	// TimeoutGrace is how long past limits.agent_timeout a run may stay running
	// before the engine cancels it: the Job's own deadline normally ends it first.
	TimeoutGrace = 2 * time.Minute
	// maxResultBytes caps the result file read from the PVC.
	maxResultBytes = 1 << 20
	// FeedbackWindow and maxFeedback bound the review feedback a run is given.
	FeedbackWindow = 14 * 24 * time.Hour
	maxFeedback    = 20
	kvCostAlerted  = "cost-unknown-alerted-on"
	// LaunchBackoff is how long a run whose own launch failed waits to try again,
	// and MaxLaunches how many tries it gets before it fails.
	LaunchBackoff = time.Minute
	MaxLaunches   = 3
)

// launchFail counts a queued run's failed launches; kept in memory, since a
// restart may well have fixed what failed.
type launchFail struct {
	n    int
	next time.Time
}

// collect finishes running runs whose Job ended or vanished, and cancels runs past
// their timeout.
func (e *Engine) collect(ctx context.Context, cfg *config.Config) {
	runs, err := e.d.Store.ActiveRuns(ctx)
	if err != nil {
		e.d.Log.Error("listing active runs", "err", err)
		return
	}
	timeout := time.Duration(cfg.Limits.AgentTimeout)
	for _, r := range runs {
		if r.Status != core.RunRunning {
			continue
		}
		if e.now().Sub(r.StartedAt) > timeout+TimeoutGrace {
			if err := e.d.Launcher.Cancel(ctx, r.ID); err != nil {
				e.d.Log.Warn("canceling a run past its timeout", "run", r.ID, "err", err)
			}
			e.finish(ctx, cfg, r, core.JobFailed, fmt.Sprintf("timed out after %s", timeout))
			continue
		}
		phase, err := e.d.Launcher.Phase(ctx, r.ID)
		if err != nil {
			e.d.Log.Warn("reading a run's Job", "run", r.ID, "err", err)
			continue
		}
		if phase == core.JobSucceeded || phase == core.JobFailed || phase == core.JobMissing {
			e.finish(ctx, cfg, r, phase, "")
		}
	}
}

// readResult reads the run's ResultFile.
func readResult(cfg *config.Config, runID int64, phase core.JobPhase) (core.RunResult, error) {
	var res core.RunResult
	path := filepath.Join(k8s.RunDir(cfg.Cluster.DataDir, runID), core.ResultFile)
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		what := map[core.JobPhase]string{core.JobMissing: "vanished", core.JobFailed: "failed", core.JobSucceeded: "succeeded"}[phase]
		if what == "" {
			what = "ended"
		}
		return res, fmt.Errorf("the Job %s without writing %s", what, core.ResultFile)
	}
	if err != nil {
		return res, err
	}
	defer f.Close()
	dec := json.NewDecoder(io.LimitReader(f, maxResultBytes))
	if err := dec.Decode(&res); err != nil {
		return res, fmt.Errorf("unreadable %s: %w", core.ResultFile, err)
	}
	return res, nil
}

// finish records how a run ended and carries out what its end state says.
// timedOut, when set, fails the run with that reason whatever its result says.
// It runs to the end even when the controller is shutting down: a run recorded
// as ended whose end is not carried out loses its hand-off and ping until Start.
func (e *Engine) finish(ctx context.Context, cfg *config.Config, r *core.Run, phase core.JobPhase, timedOut string) {
	ctx = context.WithoutCancel(ctx)
	if fresh, err := e.d.Store.GetRun(ctx, r.ID); err == nil {
		r = fresh // api-proxy may have marked it pushed
	}
	p := e.setFor(r)
	var a *agentfile.Agent
	if p.set != nil {
		a = p.set.Agents[r.Agent]
	}
	res, rerr := readResult(cfg, r.ID, phase)
	r.EndedAt, r.CostUSD = e.now(), res.CostUSD
	r.EndState, r.Detail = res.EndState, res.Detail
	r.Status, r.Error = core.RunFailed, ""
	switch {
	case timedOut != "":
		r.Error = timedOut
	case rerr != nil:
		r.Error = rerr.Error()
	case res.Error != "":
		r.Error = res.Error
	case a == nil:
		r.Error = "agent " + r.Agent + " is no longer defined"
	case res.EndState == "":
		r.Error = fmt.Sprintf("the run ended with no %s line", a.ResultLine)
	case a.Ends[res.EndState] == nil:
		r.Error = fmt.Sprintf("%s: %s is not one of its end states", a.ResultLine, res.EndState)
	default:
		r.Status = core.RunSucceeded
	}
	if err := e.d.Store.UpdateRun(ctx, r); err != nil {
		e.d.Log.Error("recording a finished run", "run", r.ID, "err", err)
		return
	}
	if err := e.d.Launcher.Cleanup(ctx, *r); err != nil {
		e.d.Log.Warn("cleaning up a run", "run", r.ID, "err", err)
	}
	if a != nil && a.Checkout != core.CheckoutNone {
		if h, err := e.d.Sources.Handle(ctx, r.Subject.Origin); err == nil {
			if ws, ok := adapter.As[adapter.Workspace](h); ok {
				if err := ws.Cleanup(ctx, adapterRun(cfg, a, r)); err != nil {
					e.d.Log.Warn("cleaning up a run's workspace", "run", r.ID, "err", err)
				}
			}
		}
	}
	if r.Status == core.RunFailed {
		e.failureAlert(ctx, r)
		return
	}
	e.d.Log.Info("finished", "run", r.ID, "agent", r.Agent, "subject", r.Subject, "end", r.EndState)
	if r.CostUSD == 0 && a.Runtime == core.RuntimeClaude {
		e.costUnknown(ctx, cfg, r)
	}
	// Its end reads the subject, which a connection not connected since a
	// restart may not have migrated: it waits for the connection
	// (applyWaitingEnds).
	if e.ready[r.Subject.Origin] {
		e.applyRunEnd(ctx, cfg, p, a, r)
	}
}

// applyRunEnd carries out a succeeded run's end and records that it did. An end
// that fails is logged and not tried again, as any engine step; only one a crash
// cut short is, by Start.
func (e *Engine) applyRunEnd(ctx context.Context, cfg *config.Config, p pinned, a *agentfile.Agent, r *core.Run) {
	if err := e.ended(ctx, cfg, p, a, r); err != nil {
		e.d.Log.Error("acting on a run's end", "run", r.ID, "err", err)
	}
	if err := e.d.Store.MarkEndApplied(ctx, r.ID); err != nil {
		e.d.Log.Error("recording a run's end as carried out", "run", r.ID, "err", err)
	}
	// Another agent's trigger may wait on this end (ends, last_end), which no
	// change at the source reports: the subject's watch looks at it again.
	e.lookAgain(r.Subject)
}

// applyMissedEnds carries out the ends of succeeded runs a crash left undone,
// or that waited for their connection, once it is ready.
func (e *Engine) applyMissedEnds(ctx context.Context, cfg *config.Config) error {
	runs, err := e.d.Store.EndsToApply(ctx)
	if err != nil {
		return err
	}
	for _, r := range runs {
		if !e.ready[r.Subject.Origin] {
			continue
		}
		p := e.setFor(r)
		var a *agentfile.Agent
		if p.set != nil {
			a = p.set.Agents[r.Agent]
		}
		if a == nil || a.Ends[r.EndState] == nil {
			e.d.Log.Warn("a missed end whose agent or end state is gone", "run", r.ID, "agent", r.Agent)
			if err := e.d.Store.MarkEndApplied(ctx, r.ID); err != nil {
				return err
			}
			continue
		}
		e.d.Log.Info("carrying out a missed end", "run", r.ID, "agent", r.Agent, "subject", r.Subject, "end", r.EndState)
		e.applyRunEnd(ctx, cfg, p, a, r)
	}
	return nil
}

// failureAlert tells me a run failed, why, and what the retry will do.
func (e *Engine) failureAlert(ctx context.Context, r *core.Run) {
	n, err := e.failedInARow(ctx, r)
	if err != nil {
		e.d.Log.Warn("counting failed runs", "run", r.ID, "err", err)
	}
	why := r.Error
	if r.Detail != "" {
		why += " (" + r.Detail + ")"
	}
	var a *agentfile.Agent
	if p := e.setFor(r); p.set != nil {
		a = p.set.Agents[r.Agent]
	}
	script := isScript(a)
	if script && n > len(RetryBackoff) && e.alertedToday(ctx, e.d.Config(), r) {
		e.d.Log.Warn("a script failed again", "run", r.ID, "agent", r.Agent, "subject", r.Subject, "why", why, "failures", n)
		return
	}
	key := r.Subject
	e.alert(ctx, "run_failed", fmt.Sprintf("%s run %d on %s failed: %s%s", r.Agent, r.ID, key, why, retryNote(n, script)), &key)
}

// ended carries out a succeeded run's end state.
func (e *Engine) ended(ctx context.Context, cfg *config.Config, p pinned, a *agentfile.Agent, r *core.Run) error {
	key := r.Subject
	now := e.now()
	st, err := e.d.Store.GetAgentSubject(ctx, a.Name, key)
	if errors.Is(err, store.ErrNotFound) {
		st, err = &store.AgentSubject{Agent: a.Name, Subject: key, FirstSeen: now}, nil
	}
	if err != nil {
		return err
	}
	marks, err := e.d.Store.GetMarks(ctx, a.Name, key)
	if err != nil {
		return err
	}
	shared, err := e.subject(ctx, key)
	if err != nil {
		return err
	}
	snap := e.forAgent(ctx, a, shared)
	if st.Snapshot == nil {
		st.Snapshot = snap
	}
	state, detail := r.EndState, r.Detail
	end := a.Ends[state]
	st.LastVersion = r.Version
	// A finished run saw its head: a hold on it is spent, unless the run handed
	// the subject on (the loop is not done with this head yet). A subject without
	// a head (an issue) has nothing a run could have seen for the hold, which
	// waits on time or people, so only its until: ends it.
	if !st.HoldSince.IsZero() && r.Version != "" && st.HoldVersion == r.Version && end.Next == "" {
		dropHold(st)
	}
	marks.ActiveAt = now
	// A hand-off that wrote nothing and pushed nothing would spin the loop, and
	// one from an agent out of rounds would only come back to it with none left,
	// so both end stuck now, as today's fixer blocked at its last round.
	if end.Next != "" && a.Stuck != "" && e.endHolds(ctx, cfg, a, st, snap, end) {
		wrote, err := e.wrote(ctx, cfg, r)
		if err != nil {
			return err
		}
		switch {
		case !wrote:
			state, detail = a.Stuck, fmt.Sprintf("%s %s changed nothing", a.ResultLine, r.EndState)
		case a.Rounds > 0 && st.Rounds >= a.Rounds:
			state, detail = a.Stuck, fmt.Sprintf("%d of %d rounds used", st.Rounds, a.Rounds)
		}
	}
	// This end state replaces whatever the agent's last one asked to ping.
	if err := e.d.Store.DeletePendingPing(ctx, a.Name, key); err != nil {
		return err
	}
	st.UpdatedAt = now
	if err := e.d.Store.PutAgentSubject(ctx, st); err != nil {
		return err
	}
	if err := e.d.Store.PutMarks(ctx, a.Name, key, marks); err != nil {
		return err
	}
	if err := e.applyEnd(ctx, cfg, p, a, st, snap, r, state, detail); err != nil {
		return err
	}
	e.endAction(ctx, cfg, a, r, state, snap)
	return nil
}

// costUnknown alerts once a day when a claude run reported no cost, so spend
// undercounts, as today.
func (e *Engine) costUnknown(ctx context.Context, cfg *config.Config, r *core.Run) {
	today := e.now().In(cfg.Location()).Format(time.DateOnly)
	if v, _ := e.d.Store.GetKV(ctx, kvCostAlerted); v == today {
		return
	}
	if err := e.d.Store.SetKV(ctx, kvCostAlerted, today, e.now()); err != nil {
		return
	}
	e.alert(ctx, "cost_unknown", fmt.Sprintf("Run %d (%s on %s) reported no cost; today's spend undercounts.", r.ID, r.Agent, r.Subject), nil)
}

// startReady starts queued runs while the global cap allows: one running run per
// subject, nothing while paused. PR work goes first, then issues, and within each
// a first-sight run after the others; an issue's first-sight run (the backfill)
// takes at most half the cap, as today's queue gave it. Otherwise oldest first. A
// workspace that cannot be prepared (a mirror that cannot sync) keeps its scope's
// runs queued; a launch the cluster refuses stops
// this pass, and one that fails for its own reason skips that run (launchFailed).
func (e *Engine) startReady(ctx context.Context, cfg *config.Config) {
	if e.paused(ctx, cfg) {
		return
	}
	runs, err := e.d.Store.ActiveRuns(ctx)
	if err != nil {
		e.d.Log.Error("listing active runs", "err", err)
		return
	}
	busy := map[core.SubjectKey]bool{}
	free := cfg.Limits.AgentJobs
	firstSight := max(cfg.Limits.AgentJobs/2, 1)
	for _, r := range runs {
		if r.Status == core.RunRunning {
			busy[r.Subject] = true
			free--
			if e.isBackfill(r) {
				firstSight--
			}
		}
	}
	slices.SortStableFunc(runs, func(a, b *core.Run) int { return e.startRank(a) - e.startRank(b) })
	failed := map[string]bool{}
	for _, r := range runs {
		if free <= 0 {
			return
		}
		backfill := e.isBackfill(r)
		// A connection that is not ready keeps its runs queued.
		if r.Status != core.RunQueued || busy[r.Subject] || (backfill && firstSight <= 0) || !e.ready[r.Subject.Origin] {
			continue
		}
		if f, ok := e.launchFails[r.ID]; ok && e.now().Before(f.next) {
			continue
		}
		started, stop := e.start(ctx, cfg, r, failed)
		if stop {
			return
		}
		if started {
			busy[r.Subject] = true
			free--
			if backfill {
				firstSight--
			}
		}
	}
}

// isBackfill reports whether r is a first-sight run on a kind after its
// adapter's first, which shares half the slots at most.
func (e *Engine) isBackfill(r *core.Run) bool {
	return e.kindRank(r.Subject) > 0 && r.Trigger == agentfile.FirstSight
}

// startRank orders queued runs: by kind in the order their adapter lists them
// (Info.Kinds), and a first-sight run after the other runs of its kind.
func (e *Engine) startRank(r *core.Run) int {
	rank := 2 * e.kindRank(r.Subject)
	if r.Trigger == agentfile.FirstSight {
		rank++
	}
	return rank
}

// kindRank is key's kind's place in its adapter's Info.Kinds, where an adapter
// lists first the kind whose runs go first.
func (e *Engine) kindRank(key core.SubjectKey) int {
	kinds := e.d.Registry.Kinds(key.Origin)
	for i, k := range kinds {
		if k.Kind == key.Kind {
			return i
		}
	}
	return len(kinds)
}

// start launches one queued run. It reports whether the run started, and whether
// the pass should stop (the API refused a launch).
func (e *Engine) start(ctx context.Context, cfg *config.Config, r *core.Run, failed map[string]bool) (started, stop bool) {
	key := r.Subject
	p := e.setFor(r)
	var a *agentfile.Agent
	if p.set != nil {
		a = p.set.Agents[r.Agent]
	}
	grant := cfg.Agents[r.Agent]
	snap, err := e.subject(ctx, key)
	switch {
	case a == nil || grant == nil:
		e.cancel(ctx, r, "agent "+r.Agent+" is disabled or has no grant")
		return false, false
	case err != nil:
		e.d.Log.Warn("a queued run's subject", "run", r.ID, "err", err)
		return false, false
	case !e.watched(a, snap):
		e.cancel(ctx, r, "the subject is no longer open")
		return false, false
	}
	// The run pins the set it starts from, and works on the newest head.
	r.AgentsConfigMap = p.name
	r.Version = snap.Version()
	var patch adapter.PodPatch
	if a.Checkout != core.CheckoutNone {
		// A scope (such as a repo) whose workspace failed once this pass is not
		// tried again until the next.
		scope := key.Origin + "/" + snap.Scope()
		if failed[scope] {
			return false, false
		}
		var ok bool
		if patch, ok = e.prepare(ctx, cfg, a, r); !ok {
			failed[scope] = true
			return false, false
		}
	}
	if a.Checkout == core.CheckoutWrite {
		id := cfg.CommitIdentity(patch.Identity)
		patch.Env = maps.Clone(patch.Env)
		if patch.Env == nil {
			patch.Env = map[string]string{}
		}
		patch.Env[core.EnvCommitName], patch.Env[core.EnvCommitEmail] = id.Name, id.Email
	}
	token, err := e.d.NewToken()
	if err != nil {
		e.d.Log.Error("minting a run token", "err", err)
		return false, true
	}
	if err := e.writeContext(ctx, cfg, a, r, snap); err != nil {
		e.d.Log.Error("writing a run context", "run", r.ID, "err", err)
		return false, false
	}
	r.Status, r.StartedAt, r.TokenHash = core.RunRunning, e.now(), core.HashToken(token)
	// Recorded before the launch, so api-proxy knows the token when the pod calls.
	if err := e.d.Store.UpdateRun(ctx, r); err != nil {
		e.d.Log.Error("starting a run", "run", r.ID, "err", err)
		return false, true
	}
	spec := core.LaunchSpec{
		Run: *r, Runtime: a.Runtime, Image: cfg.Images[imageKey(a)], Model: cfg.ModelFor(a.Name, a.Model),
		Script: a.Run, Checkout: a.Checkout, Sandbox: a.UsesSandbox(), Token: token,
		Env: patch.Env, Mounts: patch.Mounts, Timeout: time.Duration(cfg.Limits.AgentTimeout),
		Tools: e.tools(cfg, a, r), SecretEnv: e.secretEnv(),
	}
	if err := e.d.Launcher.Launch(ctx, spec); err != nil {
		return false, e.launchFailed(ctx, r, err)
	}
	delete(e.launchFails, r.ID)
	e.d.Log.Info("started", "run", r.ID, "agent", r.Agent, "subject", key, "head", short(r.Version))
	return true, false
}

// launchFailed handles a refused launch and reports whether the pass should stop.
// The run goes back to queued (a pod that did get created has a token that no
// longer matches). The cluster's error stops the pass, since every launch would
// meet it; this run's own skips it for LaunchBackoff, so it cannot block the
// queue, and fails it after MaxLaunches so the retry path and its alert take over.
func (e *Engine) launchFailed(ctx context.Context, r *core.Run, err error) bool {
	key := r.Subject
	r.Status, r.StartedAt, r.TokenHash = core.RunQueued, time.Time{}, ""
	if errors.Is(err, core.ErrNotReady) {
		// An adapter pod still building its tools: the run waits its turn.
		e.updateRun(ctx, r, "requeueing a run")
		e.d.Log.Info("waiting to launch", "run", r.ID, "agent", r.Agent, "subject", key, "why", err)
		return false
	}
	if clusterWide(err) {
		e.updateRun(ctx, r, "requeueing a run")
		e.alert(ctx, "launch", fmt.Sprintf("Launching %s run %d on %s failed: %v", r.Agent, r.ID, key, err), &key)
		return true
	}
	f := e.launchFails[r.ID]
	f.n++
	f.next = e.now().Add(LaunchBackoff)
	if f.n < MaxLaunches {
		e.launchFails[r.ID] = f
		e.updateRun(ctx, r, "requeueing a run")
		e.alert(ctx, "launch", fmt.Sprintf("Launching %s run %d on %s failed (try %d of %d): %v", r.Agent, r.ID, key, f.n, MaxLaunches, err), &key)
		return false
	}
	delete(e.launchFails, r.ID)
	r.Status, r.EndedAt = core.RunFailed, e.now()
	r.Error = fmt.Sprintf("launching failed %d times: %v", f.n, err)
	e.updateRun(ctx, r, "failing a run")
	e.failureAlert(ctx, r)
	return false
}

func (e *Engine) updateRun(ctx context.Context, r *core.Run, what string) {
	if err := e.d.Store.UpdateRun(ctx, r); err != nil {
		e.d.Log.Error(what, "run", r.ID, "err", err)
	}
}

// clusterWide reports whether a launch error is the cluster's rather than one
// run's: the API refusing us, missing, throttling, failing, or out of reach.
func clusterWide(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		code := status.Status().Code
		return code == http.StatusUnauthorized || code == http.StatusForbidden || code == http.StatusNotFound ||
			code == http.StatusTooManyRequests || code >= 500
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// tools are the adapters' tools run r gets: those of its subject's connection
// and of every connection the agent has a grant on, which the tool's When
// takes for the run. A name an earlier connection's tool took (the subject's
// first, then the rest by name) is not given again.
func (e *Engine) tools(cfg *config.Config, a *agentfile.Agent, r *core.Run) []core.ToolMount {
	conns := []string{r.Subject.Origin}
	for _, conn := range slices.Sorted(maps.Keys(cfg.Agents[r.Agent])) {
		if conn != r.Subject.Origin {
			conns = append(conns, conn)
		}
	}
	adapters := cfg.Adapters()
	taken := map[string]bool{}
	var out []core.ToolMount
	for _, conn := range conns {
		info, ok := e.d.Registry.Info(adapters[conn])
		if !ok {
			continue
		}
		m := core.ToolMount{Conn: conn}
		for _, t := range info.Tools {
			if t.Gets(a.Checkout, conn, r.Subject.Origin) && !taken[t.Name] {
				taken[t.Name] = true
				m.Tools = append(m.Tools, core.RunTool{Name: t.Name, Allow: t.AllowRules(), Files: t.RunFiles})
			}
		}
		if len(m.Tools) > 0 {
			out = append(out, m)
		}
	}
	return out
}

// secretEnv are the variable names every adapter that reported says a run pod
// must not pass to its agent.
func (e *Engine) secretEnv() []string {
	var out []string
	for _, name := range e.d.Registry.Names() {
		info, _ := e.d.Registry.Info(name)
		out = append(out, info.SecretEnv...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func imageKey(a *agentfile.Agent) string {
	switch {
	case a.Image != "":
		return a.Image
	case a.Runtime == core.RuntimeScript:
		return "sandbox"
	}
	return "agent"
}

// prepare is the pod patch of a run that checks out code, from the Workspace of
// its subject's connection, and whether there is one.
func (e *Engine) prepare(ctx context.Context, cfg *config.Config, a *agentfile.Agent, r *core.Run) (adapter.PodPatch, bool) {
	key := r.Subject
	h, err := e.d.Sources.Handle(ctx, key.Origin)
	if engadapter.Unavailable(err) {
		return adapter.PodPatch{}, false // the outage is alerted where it is found
	}
	if err != nil {
		e.alert(ctx, "config", fmt.Sprintf("Preparing %s run %d on %s: %v", r.Agent, r.ID, key, err), &key)
		return adapter.PodPatch{}, false
	}
	ws, ok := adapter.As[adapter.Workspace](h)
	if !ok {
		e.alert(ctx, "config", fmt.Sprintf("%s checks out code, but connection %s has no workspace; run %d waits", r.Agent, key.Origin, r.ID), &key)
		return adapter.PodPatch{}, false
	}
	patch, err := ws.Prepare(ctx, adapterRun(cfg, a, r))
	if err != nil {
		e.adapterAlerts(ctx, key.Origin, nil, err)
		return adapter.PodPatch{}, false
	}
	return patch, true
}

// runVars are the prompt values snap's source gives a run on it, if any.
func (e *Engine) runVars(ctx context.Context, snap core.Snapshot) map[string]string {
	h, err := e.d.Sources.Handle(ctx, snap.Key().Origin)
	if err != nil {
		return nil
	}
	if rv, ok := adapter.As[adapter.RunVars](h); ok {
		return rv.RunVars(snap)
	}
	return nil
}

// cancel ends a queued run that can no longer start.
func (e *Engine) cancel(ctx context.Context, r *core.Run, why string) {
	delete(e.launchFails, r.ID)
	r.Status, r.Error, r.EndedAt = core.RunCanceled, why, e.now()
	if err := e.d.Store.UpdateRun(ctx, r); err != nil {
		e.d.Log.Error("canceling a run", "run", r.ID, "err", err)
	}
	e.d.Log.Info("canceled", "run", r.ID, "agent", r.Agent, "subject", r.Subject, "why", why)
}

// writeContext writes the run's RunContextFile into its run dir.
func (e *Engine) writeContext(ctx context.Context, cfg *config.Config, a *agentfile.Agent, r *core.Run, snap core.Snapshot) error {
	st, err := e.d.Store.GetAgentSubject(ctx, a.Name, r.Subject)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	rc := core.RunContext{
		RunID: r.ID, Agent: r.Agent, Subject: r.Subject, Kind: r.Subject.Kind, Trigger: r.Trigger, Version: r.Version, URL: snap.URL(),
		Grant: RenderGrant(cfg, a.Name, r.Subject.Origin), Vars: e.runVars(ctx, snap),
		Config: cfg.JSONValues(r.Subject.Origin), Snapshot: e.forAgent(ctx, a, snap).CEL(),
	}
	if st != nil {
		rc.LastVersion = st.LastVersion
	}
	if rc.Earlier, err = e.earlier(ctx, r); err != nil {
		return err
	}
	fb, err := e.d.Store.FeedbackFor(ctx, a.Name, e.now().Add(-FeedbackWindow))
	if err != nil {
		return err
	}
	for i, f := range fb {
		if i == maxFeedback {
			break
		}
		rc.Feedback = append(rc.Feedback, f.Feedback)
	}
	dir := k8s.RunDir(cfg.Cluster.DataDir, r.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(rc, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, core.RunContextFile+".tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, core.RunContextFile))
}

// earlier is the audit of the agent's newest earlier run on this head that failed
// (a crash or timeout cut it short), so the rerun knows what is already done.
func (e *Engine) earlier(ctx context.Context, r *core.Run) ([]core.AuditEntry, error) {
	runs, err := e.d.Store.SubjectRuns(ctx, r.Subject, r.Agent, 10)
	if err != nil {
		return nil, err
	}
	for _, prev := range runs {
		if prev.ID >= r.ID || prev.Version != r.Version {
			continue
		}
		if prev.Status != core.RunFailed {
			return nil, nil // a run that ended cleanly on this head came after any crash
		}
		entries, err := e.d.Store.RunAudit(ctx, prev.ID)
		if err != nil {
			return nil, err
		}
		out := make([]core.AuditEntry, len(entries))
		for i, en := range entries {
			out[i] = *en
		}
		return out, nil
	}
	return nil, nil
}
