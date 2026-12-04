package github

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
)

// failedConclusions read as CI failing once every check finished.
var failedConclusions = map[string]bool{"failure": true, "timed_out": true, "cancelled": true, "action_required": true}

type checkRun struct {
	ID         int64  `json:"id"`
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	CheckSuite *struct {
		ID int64 `json:"id"`
	} `json:"check_suite"`
}

type workflowRun struct {
	ID           int64  `json:"id"`
	Name         string `json:"name"`
	Path         string `json:"path"`
	WorkflowID   int64  `json:"workflow_id"`
	Event        string `json:"event"`
	Status       string `json:"status"`
	Conclusion   string `json:"conclusion"`
	CheckSuiteID int64  `json:"check_suite_id"`
}

// CI is the CI state of the PR's current head, the ci scope fetch.
func (c *Client) CI(ctx context.Context, key core.SubjectKey, ignoreChecks []string) (core.CI, error) {
	var p pull
	if err := c.Get(ctx, c.snapToken, fmt.Sprintf("/repos/%s/pulls/%d", key.Repo, key.Number), &p); err != nil {
		return core.CI{}, err
	}
	return c.headCI(ctx, key.Repo, p.Head.SHA, ignoreChecks)
}

// ComputeCI is DESIGN 4.3's CI state of a head: awaiting_approval while any run is
// held for a maintainer, none when the head has no checks, success when every check
// it has is ignored (as today, so a hold opens at once rather than after the
// no-checks wait), pending until every check finished, then failure or success.
// Checks named in ignore are left out of the result too. The engine can call it
// again on a shared snapshot's CI with one agent's ignore_checks.
func ComputeCI(checks []core.CheckRun, held []core.HeldRun, ignore []string) core.CI {
	ci := core.CI{HeldRuns: held}
	for _, ch := range checks {
		if !slices.Contains(ignore, ch.Name) {
			ci.Checks = append(ci.Checks, ch)
		}
	}
	switch {
	case len(held) > 0:
		ci.State = core.CIAwaitingApproval
	case len(checks) == 0:
		ci.State = core.CINone
	case len(ci.Checks) == 0:
		ci.State = core.CISuccess
	case slices.ContainsFunc(ci.Checks, func(ch core.CheckRun) bool { return ch.Status != "completed" }):
		// A failure reads pending until every check finished, so all failures are
		// known (and logs complete) before the fixer looks.
		ci.State = core.CIPending
	case slices.ContainsFunc(ci.Checks, func(ch core.CheckRun) bool { return failedConclusions[ch.Conclusion] }):
		ci.State = core.CIFailure
	default:
		ci.State = core.CISuccess
	}
	return ci
}

func (c *Client) headCI(ctx context.Context, repo, head string, ignore []string) (core.CI, error) {
	runs, superseded, err := c.workflowRuns(ctx, repo, head)
	if IsForbidden(err) {
		// No Actions read: no suite is left out and none is held, as today.
		runs, superseded, err = nil, nil, nil
	}
	if err != nil {
		return core.CI{}, err
	}
	checks, err := c.latestChecks(ctx, repo, head, superseded)
	if err != nil {
		return core.CI{}, err
	}
	return ComputeCI(checks, heldRuns(runs), ignore), nil
}

// HeldRuns is the head's current pull_request Actions runs that wait for a
// maintainer's approval. Unlike a snapshot, it fails when Actions cannot be read.
func (c *Client) HeldRuns(ctx context.Context, repo, head string) ([]core.HeldRun, error) {
	runs, _, err := c.workflowRuns(ctx, repo, head)
	if err != nil {
		return nil, err
	}
	return heldRuns(runs), nil
}

// workflowRuns is the current Actions runs on head and the check suites of the
// superseded ones. The newest run (highest id) of each workflow and event is
// current; an older one was superseded, say canceled by concurrency, and no longer
// counts on GitHub. Re-run attempts stay in their run.
func (c *Client) workflowRuns(ctx context.Context, repo, head string) ([]workflowRun, map[int64]bool, error) {
	if head == "" {
		return nil, nil, nil
	}
	path := fmt.Sprintf("/repos/%s/actions/runs?head_sha=%s&per_page=100", repo, head)
	runs, err := GetAll[workflowRun](ctx, c, c.snapToken, path, "workflow_runs")
	if err != nil {
		return nil, nil, err
	}
	slices.SortFunc(runs, byID)
	type wf struct {
		id    int64
		event string
	}
	newest := map[wf]workflowRun{}
	superseded := map[int64]bool{}
	for _, r := range runs {
		k := wf{r.WorkflowID, r.Event}
		if prev, ok := newest[k]; ok && prev.CheckSuiteID != 0 {
			superseded[prev.CheckSuiteID] = true
		}
		newest[k] = r
	}
	current := slices.SortedFunc(maps.Values(newest), byID)
	return current, superseded, nil
}

// heldRuns are the runs GitHub holds for approval: completed with conclusion
// action_required, before any check run exists. Only pull_request runs count;
// comment-triggered runs are not the PR's CI.
func heldRuns(runs []workflowRun) []core.HeldRun {
	var out []core.HeldRun
	for _, r := range runs {
		if r.Event == "pull_request" && r.Conclusion == "action_required" {
			out = append(out, core.HeldRun{ID: r.ID, Name: r.Name, Path: r.Path})
		}
	}
	return out
}

// latestChecks is the check runs on head that count, as GitHub's PR rollup counts
// them: the newest (highest id, so the latest attempt) of each name in each suite,
// leaving out superseded suites. The check-runs endpoint returns those too, even
// with its default filter=latest, and their failures must not read as CI failing.
func (c *Client) latestChecks(ctx context.Context, repo, head string, superseded map[int64]bool) ([]core.CheckRun, error) {
	if head == "" {
		return nil, nil
	}
	path := fmt.Sprintf("/repos/%s/commits/%s/check-runs?per_page=100", repo, head)
	all, err := GetAll[checkRun](ctx, c, c.snapToken, path, "check_runs")
	if err != nil {
		return nil, err
	}
	type key struct {
		suite int64
		name  string
	}
	latest := map[key]checkRun{}
	for _, ch := range all {
		var suite int64
		if ch.CheckSuite != nil {
			suite = ch.CheckSuite.ID
		}
		if superseded[suite] {
			continue
		}
		k := key{suite, ch.Name}
		if prev, ok := latest[k]; !ok || ch.ID > prev.ID {
			latest[k] = ch
		}
	}
	runs := make([]checkRun, 0, len(latest))
	for _, ch := range latest {
		runs = append(runs, ch)
	}
	slices.SortFunc(runs, func(a, b checkRun) int {
		if n := strings.Compare(a.Name, b.Name); n != 0 {
			return n
		}
		return cmp.Compare(a.ID, b.ID)
	})
	out := make([]core.CheckRun, len(runs))
	for i, ch := range runs {
		out[i] = core.CheckRun{Name: ch.Name, Status: ch.Status, Conclusion: ch.Conclusion}
	}
	return out, nil
}

func byID(a, b workflowRun) int { return cmp.Compare(a.ID, b.ID) }
