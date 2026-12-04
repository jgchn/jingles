package engine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
)

// RetryBackoff is how long the engine waits before it reruns a failed run, by how
// many runs of that agent on that subject and head have failed in a row. A run
// fails when its pod exits nonzero, writes no or an invalid result line, or times
// out; a script exits 1 to mean "decide later" (the model is down, a read failed),
// which today's Python retried on a later poll. After the last, it stops: the
// failure alert says so, and only a new trigger runs the agent again.
var RetryBackoff = []time.Duration{5 * time.Minute, 15 * time.Minute, 45 * time.Minute}

// retryWindow is how far back the retry pass looks for failed runs: well past the
// last backoff, so no retry that is due is missed while the engine runs.
const retryWindow = 2 * time.Hour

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
		if p.Status != core.RunFailed || p.HeadSHA != r.HeadSHA {
			break
		}
		n++
	}
	return n, nil
}

// retryIn is how long after the nth failure in a row the rerun comes, and false
// when there is none.
func retryIn(n int) (time.Duration, bool) {
	if n < 1 || n > len(RetryBackoff) {
		return 0, false
	}
	return RetryBackoff[n-1], true
}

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
	wait, ok := retryIn(n)
	if !ok || e.now().Before(f.EndedAt.Add(wait)) {
		return nil
	}
	name, set := e.d.Agents.Current()
	if set == nil || set.Agents[f.Agent] == nil || cfg.Agents[f.Agent] == nil {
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
	if cur := snap.CEL(); snap.Head() != f.HeadSHA || !e.watched(set.Agents[f.Agent], cur) || !e.inGrant(ctx, cfg, f.Agent, cur) {
		return nil
	}
	r := &core.Run{
		Agent: f.Agent, Kind: f.Kind, Subject: f.Subject, Trigger: f.Trigger, HeadSHA: f.HeadSHA,
		Status: core.RunQueued, AgentsConfigMap: name, CreatedAt: e.now(),
	}
	if err := e.d.Store.CreateRun(ctx, r); err != nil {
		return err
	}
	e.d.Log.Info("queued a retry", "run", r.ID, "of", f.ID, "agent", f.Agent, "subject", f.Subject, "failures", n)
	return nil
}

// retryNote is what a failure alert adds about the retry.
func retryNote(n int) string {
	if wait, ok := retryIn(n); ok {
		return fmt.Sprintf("; retrying in %s", wait)
	}
	return fmt.Sprintf("; %d failures in a row on this head, so no more retries", n)
}
