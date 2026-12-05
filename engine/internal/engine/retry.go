package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
)

// RetryBackoff is how long the engine waits before it reruns a failed run, by how
// many runs of that agent on that subject and head have failed in a row. A run
// fails when its pod exits nonzero, writes no or an invalid result line, or times
// out; a script exits 1 to mean "decide later" (the model is down, a read failed),
// which today's Python asked again every poll. After the last, a script keeps
// retrying every RetryEvery while its head and subject are unchanged, with one
// alert a day; any other agent stops, since its runs cost a model's time, and
// only a new trigger runs it again. The failure alert says which.
var RetryBackoff = []time.Duration{5 * time.Minute, 15 * time.Minute, 45 * time.Minute}

// RetryEvery is how often a script retries once RetryBackoff is used up.
const RetryEvery = time.Hour

// retryWindow is how far back the retry pass looks for failed runs: well past
// RetryEvery, so a retry that is due is not missed after the engine was down.
const retryWindow = 7 * 24 * time.Hour

// kvRetryAlerted, plus the agent and subject, holds the day a script's capped
// retries last alerted.
const kvRetryAlerted = "retry-alerted-on/"

// retryFailed reruns failed runs whose backoff is over. Each agent and subject is
// looked at once, through its newest failed run.
func (e *Engine) retryFailed(ctx context.Context, cfg *config.Config) {
	failed, err := e.d.Store.FailedRunsSince(ctx, e.now().Add(-retryWindow))
	if err != nil {
		e.d.Log.Error("listing failed runs", "err", err)
		return
	}
	seen := map[string]bool{}
	for _, f := range failed {
		k := f.Agent + " " + f.Subject.String()
		if seen[k] {
			continue
		}
		seen[k] = true
		if err := e.retry(ctx, cfg, f); err != nil {
			e.d.Log.Error("retrying a failed run", "run", f.ID, "err", err)
		}
	}
}

// failedInARow is how many of the agent's runs on r's subject failed in a row on
// r's head, counting back from r; 0 when a newer run exists, since that one is
// what happens next.
func (e *Engine) failedInARow(ctx context.Context, r *core.Run) (int, error) {
	runs, err := e.d.Store.SubjectRuns(ctx, r.Subject, r.Agent, len(RetryBackoff)+2)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, p := range runs {
		if p.ID > r.ID {
			return 0, nil
		}
		if p.Status != core.RunFailed || p.Version != r.Version {
			break
		}
		n++
	}
	return n, nil
}

// retryIn is how long after the nth failure in a row the rerun comes, and false
// when there is none.
func retryIn(n int, script bool) (time.Duration, bool) {
	switch {
	case n < 1:
		return 0, false
	case n <= len(RetryBackoff):
		return RetryBackoff[n-1], true
	case script:
		return RetryEvery, true
	}
	return 0, false
}

func isScript(a *agentfile.Agent) bool { return a != nil && a.Runtime == core.RuntimeScript }

// retry queues the rerun of failed run f once its backoff is over: same agent,
// subject, head, and trigger, so the agent sees the same task, plus the failed
// run's audit as Earlier. It is the same run again, so it uses no round and asks
// no gate. A subject that moved on (a new head, closed, out of the grant) is the
// triggers' to run, not the retry's.
func (e *Engine) retry(ctx context.Context, cfg *config.Config, f *core.Run) error {
	n, err := e.failedInARow(ctx, f)
	if err != nil {
		return err
	}
	name, set := e.d.Agents.Current()
	if set == nil || set.Agents[f.Agent] == nil || cfg.Agents[f.Agent] == nil {
		return nil
	}
	wait, ok := retryIn(n, isScript(set.Agents[f.Agent]))
	if !ok || e.now().Before(f.EndedAt.Add(wait)) {
		return nil
	}
	shared, err := e.subject(ctx, f.Subject)
	if errors.Is(err, errNoSnapshot) {
		return nil
	}
	if err != nil {
		return err
	}
	snap := e.forAgent(ctx, cfg, set.Agents[f.Agent], shared)
	if cur := snap.CEL(); snap.Version() != f.Version || !e.watched(set.Agents[f.Agent], cur) || !e.inGrant(ctx, cfg, f.Agent, snap.Key().Origin, cur) {
		return nil
	}
	r := &core.Run{
		Agent: f.Agent, Subject: f.Subject, Trigger: f.Trigger, Version: f.Version,
		Status: core.RunQueued, AgentsConfigMap: name, CreatedAt: e.now(),
	}
	if err := e.d.Store.CreateRun(ctx, r); err != nil {
		return err
	}
	e.d.Log.Info("queued a retry", "run", r.ID, "of", f.ID, "agent", f.Agent, "subject", f.Subject, "failures", n)
	return nil
}

// retryNote is what a failure alert adds about the retry.
func retryNote(n int, script bool) string {
	wait, ok := retryIn(n, script)
	switch {
	case !ok:
		return fmt.Sprintf("; %d failures in a row on this head, so no more retries", n)
	case n > len(RetryBackoff):
		return fmt.Sprintf("; retrying every %s while the head is unchanged, with this alert once a day", wait)
	}
	return fmt.Sprintf("; retrying in %s", wait)
}

// alertedToday reports whether a script's capped retries on the subject already
// alerted today, and records that they have now.
func (e *Engine) alertedToday(ctx context.Context, cfg *config.Config, r *core.Run) bool {
	k := kvRetryAlerted + r.Agent + "/" + r.Subject.String()
	today := e.now().In(cfg.Location()).Format(time.DateOnly)
	if v, _ := e.d.Store.GetKV(ctx, k); v == today {
		return true
	}
	if err := e.d.Store.SetKV(ctx, k, today, e.now()); err != nil {
		e.d.Log.Warn("recording a retry alert", "run", r.ID, "err", err)
	}
	return false
}
