package ghclient

import (
	"context"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapters/github/ghcore"
)

const base = "/repos/" + repo

func pullJSON(edit map[string]any) map[string]any {
	p := map[string]any{
		"node_id":       "PR_7",
		"number":        7,
		"title":         "Add routing",
		"user":          usr("alice"),
		"state":         "open",
		"draft":         false,
		"merged_at":     nil,
		"mergeable":     true,
		"additions":     120,
		"deletions":     30,
		"changed_files": 4,
		"head":          map[string]any{"sha": headSHA, "ref": "routing", "repo": map[string]any{"full_name": "alice/inference-sim"}},
		"base":          map[string]any{"ref": "main"},
		"labels":        []any{map[string]any{"name": "bug"}},
		"updated_at":    at(2),
		// Pending requests: none of mine unless a test adds them.
		"requested_reviewers": []any{usr("bob")},
		"requested_teams":     []any{},
	}
	maps.Copy(p, edit)
	return p
}

// prRoutes answers every read a PR snapshot makes, with nothing on the PR yet.
func prRoutes(p map[string]any) map[string]any {
	return map[string]any{
		base + "/pulls/7":                            p,
		base + "/pulls/7/reviews":                    []any{},
		base + "/issues/7/comments":                  []any{},
		base + "/pulls/7/comments":                   []any{},
		base + "/issues/7/timeline":                  []any{},
		base + "/actions/runs":                       map[string]any{"total_count": 0, "workflow_runs": []any{}},
		base + "/commits/" + headSHA + "/check-runs": map[string]any{"total_count": 0, "check_runs": []any{}},
		"/user/teams": []any{
			map[string]any{"slug": "core", "organization": map[string]any{"login": "inference-sim"}},
			map[string]any{"slug": "elsewhere", "organization": map[string]any{"login": "other-org"}},
		},
	}
}

func snapshot(t *testing.T, routes map[string]any, opts SnapshotOptions) *PR {
	t.Helper()
	c := newClient(t, newFake(t, routes))
	pr, err := c.PRSnapshot(context.Background(), prKey, opts)
	if err != nil {
		t.Fatal(err)
	}
	return pr
}

func TestPRSnapshot(t *testing.T) {
	routes := prRoutes(pullJSON(map[string]any{"requested_reviewers": []any{usr("JGCHN")}}))
	routes[base+"/pulls/7/reviews"] = []any{
		map[string]any{"id": 11, "user": usr(owner), "body": "Summary\n\n" + marker(3), "state": "COMMENTED", "submitted_at": at(5)},
		map[string]any{"id": 12, "user": usr("bob"), "body": "", "state": "PENDING", "submitted_at": nil},
		map[string]any{"id": 13, "user": usr("carol"), "body": "lgtm", "state": "APPROVED", "submitted_at": at(3)},
	}
	routes[base+"/issues/7/comments"] = []any{
		map[string]any{"id": 21, "user": bot("ci-bot"), "body": "coverage", "created_at": at(6)},
	}
	routes[base+"/pulls/7/comments"] = []any{
		// An inline comment of the marked review is Jingles', marker or not.
		map[string]any{"id": 30, "user": usr(owner), "body": "nit", "created_at": at(7), "pull_request_review_id": 11},
		map[string]any{"id": 31, "user": usr(owner), "body": "my own note", "created_at": at(4), "pull_request_review_id": 99, "in_reply_to_id": 30},
	}
	routes[base+"/issues/7/timeline"] = []any{
		map[string]any{"event": "committed"},
		map[string]any{"event": "review_requested", "requested_reviewer": usr(owner), "created_at": at(1)},
	}
	pr := snapshot(t, routes, SnapshotOptions{})
	want := &PR{
		Repo: repo, Number: 7, NodeID: "PR_7", Title: "Add routing", AuthorLogin: "alice",
		HeadSHA: headSHA, HeadRef: "routing", HeadRepo: "alice/inference-sim", Base: "main",
		State: "open", Mergeable: "MERGEABLE", CI: CI{State: CINone},
		Additions: 120, Deletions: 30, Files: 4,
		Labels:       []string{"bug"},
		RequestedNow: true, RequestedEver: true, LastRequestedAt: hours(1),
		// carol's review (3h) and my unmarked inline note (4h) are human; the marked
		// review (5h), the bot (6h), and the marked review's comment (7h) are not.
		HumanActivityAt: hours(4),
		UpdatedAt:       hours(2),
	}
	if !equalPR(pr, want) {
		t.Errorf("PRSnapshot =\n%+v\nwant\n%+v", pr, want)
	}
}

func equalPR(a, b *PR) bool {
	return a.Repo == b.Repo && a.Number == b.Number && a.NodeID == b.NodeID && a.Title == b.Title &&
		a.AuthorLogin == b.AuthorLogin && a.HeadSHA == b.HeadSHA && a.HeadRef == b.HeadRef && a.HeadRepo == b.HeadRepo &&
		a.Base == b.Base && a.State == b.State && a.Draft == b.Draft && a.Mergeable == b.Mergeable &&
		a.Additions == b.Additions && a.Deletions == b.Deletions && a.Files == b.Files &&
		equalCI(a.CI, b.CI) && slices.Equal(a.Labels, b.Labels) &&
		a.RequestedNow == b.RequestedNow && a.RequestedEver == b.RequestedEver &&
		a.LastRequestedAt.Equal(b.LastRequestedAt) && a.HumanActivityAt.Equal(b.HumanActivityAt) &&
		a.MentionedAt.Equal(b.MentionedAt) && a.UpdatedAt.Equal(b.UpdatedAt)
}

func equalCI(a, b CI) bool {
	return a.State == b.State && slices.Equal(a.Checks, b.Checks) && slices.Equal(a.HeldRuns, b.HeldRuns)
}

func TestPRStates(t *testing.T) {
	for _, tc := range []struct {
		name      string
		edit      map[string]any
		state     string
		draft     bool
		mergeable string
		headRepo  string
	}{
		{"open", nil, "open", false, "MERGEABLE", "alice/inference-sim"},
		{"draft", map[string]any{"draft": true}, "open", true, "MERGEABLE", "alice/inference-sim"},
		{"closed", map[string]any{"state": "closed", "mergeable": false}, "closed", false, "CONFLICTING", "alice/inference-sim"},
		{"merged", map[string]any{"state": "closed", "merged_at": at(3)}, "merged", false, "MERGEABLE", "alice/inference-sim"},
		{"mergeable unknown", map[string]any{"mergeable": nil}, "open", false, "UNKNOWN", "alice/inference-sim"},
		{"fork deleted", map[string]any{"head": map[string]any{"sha": headSHA, "ref": "x", "repo": nil}, "user": nil}, "open", false, "MERGEABLE", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pr := snapshot(t, prRoutes(pullJSON(tc.edit)), SnapshotOptions{})
			if pr.State != tc.state || pr.Draft != tc.draft || pr.Mergeable != tc.mergeable || pr.HeadRepo != tc.headRepo {
				t.Errorf("state %q draft %v mergeable %q head repo %q", pr.State, pr.Draft, pr.Mergeable, pr.HeadRepo)
			}
		})
	}
	if pr := snapshot(t, prRoutes(pullJSON(map[string]any{"user": nil})), SnapshotOptions{}); pr.AuthorLogin != "ghost" {
		t.Errorf("a deleted author is %q", pr.AuthorLogin)
	}
}

func check(id int64, name, conclusion string, suite int64) map[string]any {
	return map[string]any{"id": id, "name": name, "status": "completed", "conclusion": conclusion, "check_suite": map[string]any{"id": suite}}
}

func workflowRunJSON(id, workflow, suite int64, edit map[string]any) map[string]any {
	r := map[string]any{"id": id, "workflow_id": workflow, "event": "pull_request", "check_suite_id": suite, "status": "completed", "conclusion": "success"}
	maps.Copy(r, edit)
	return r
}

// inference-sim#2781: CI run 10 (suite 100) was canceled when CI run 20 (suite
// 200) started on the same head; run 20 failed required on attempt 1 and passed on
// attempt 2.
var (
	staleChecks = []any{
		check(1, "required", "failure", 100),
		check(2, "oracle-sglang / oracle", "failure", 100),
		check(3, "oracle-sglang / oracle-checks", "cancelled", 100),
		check(4, "required", "failure", 200),
		check(5, "oracle-sglang / oracle", "success", 200),
		check(6, "oracle-sglang / oracle-checks", "success", 200),
		check(7, "required", "success", 200),
	}
	ciRuns = []any{workflowRunJSON(20, 1, 200, nil), workflowRunJSON(10, 1, 100, map[string]any{"conclusion": "cancelled"})}
	heldCI = workflowRunJSON(30, 2, 300, map[string]any{"name": "CI", "path": ".github/workflows/ci.yml", "conclusion": "action_required"})
)

func done(name, conclusion string) CheckRun {
	return CheckRun{Name: name, Status: "completed", Conclusion: conclusion}
}

func TestCI(t *testing.T) {
	forbidden := status(403)
	for _, tc := range []struct {
		name   string
		checks []any
		runs   any // workflow runs, or a handler
		ignore []string
		want   CI
	}{
		{"no checks", nil, nil, nil, CI{State: CINone}},
		{
			"newest check per name per suite, superseded runs left out", staleChecks, ciRuns, nil,
			CI{State: CISuccess, Checks: []CheckRun{
				done("oracle-sglang / oracle", "success"), done("oracle-sglang / oracle-checks", "success"), done("required", "success"),
			}},
		},
		{
			"same-named checks of other workflows count",
			append(slices.Clone(staleChecks), check(8, "required", "failure", 300)),
			append(slices.Clone(ciRuns), workflowRunJSON(30, 2, 300, nil)), nil,
			CI{State: CIFailure, Checks: []CheckRun{
				done("oracle-sglang / oracle", "success"), done("oracle-sglang / oracle-checks", "success"),
				done("required", "success"), done("required", "failure"),
			}},
		},
		{
			"without Actions read earlier attempts still drop",
			[]any{check(4, "required", "failure", 200), check(7, "required", "success", 200)}, forbidden, nil,
			CI{State: CISuccess, Checks: []CheckRun{done("required", "success")}},
		},
		{
			"held pull_request runs await approval; comment-triggered ones do not count", nil,
			[]any{heldCI, workflowRunJSON(31, 3, 301, map[string]any{"event": "pull_request_review_comment", "conclusion": "action_required"})}, nil,
			CI{State: CIAwaitingApproval, HeldRuns: []HeldRun{{ID: 30, Name: "CI", Path: ".github/workflows/ci.yml"}}},
		},
		{"without Actions read nothing is held", nil, forbidden, nil, CI{State: CINone}},
		{
			"a failure reads pending until every check finished",
			[]any{check(1, "lint", "failure", 1), map[string]any{"id": 2, "name": "test", "status": "in_progress", "conclusion": nil, "check_suite": map[string]any{"id": 1}}}, nil, nil,
			CI{State: CIPending, Checks: []CheckRun{done("lint", "failure"), {Name: "test", Status: "in_progress"}}},
		},
		{
			"timed_out fails; neutral and skipped pass",
			[]any{check(1, "a", "timed_out", 1), check(2, "b", "neutral", 1), check(3, "c", "skipped", 1)}, nil, nil,
			CI{State: CIFailure, Checks: []CheckRun{done("a", "timed_out"), done("b", "neutral"), done("c", "skipped")}},
		},
		{
			"ignored checks are left out",
			[]any{check(1, "codecov/patch", "failure", 1), check(2, "test", "success", 1)}, nil, []string{"codecov/patch"},
			CI{State: CISuccess, Checks: []CheckRun{done("test", "success")}},
		},
		{
			"only ignored checks is success, not none",
			[]any{check(1, "codecov/patch", "failure", 1)}, nil, []string{"codecov/patch"},
			CI{State: CISuccess},
		},
		{
			"ignore_checks never opens a held run",
			[]any{check(1, "codecov/patch", "success", 1)}, []any{heldCI}, []string{"codecov/patch"},
			CI{State: CIAwaitingApproval, HeldRuns: []HeldRun{{ID: 30, Name: "CI", Path: ".github/workflows/ci.yml"}}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := prRoutes(pullJSON(nil))
			if tc.checks != nil {
				routes[base+"/commits/"+headSHA+"/check-runs"] = map[string]any{"check_runs": tc.checks}
			}
			if tc.runs != nil {
				if h, ok := tc.runs.(http.HandlerFunc); ok {
					routes[base+"/actions/runs"] = h
				} else {
					routes[base+"/actions/runs"] = map[string]any{"workflow_runs": tc.runs}
				}
			}
			if pr := snapshot(t, routes, SnapshotOptions{IgnoreChecks: tc.ignore}); !equalCI(pr.CI, tc.want) {
				t.Errorf("snapshot CI = %+v, want %+v", pr.CI, tc.want)
			}
			c := newClient(t, newFake(t, routes))
			ci, err := c.CI(context.Background(), prKey, tc.ignore)
			if err != nil || !equalCI(ci, tc.want) {
				t.Errorf("CI = %+v, %v, want %+v", ci, err, tc.want)
			}
		})
	}
}

func TestCIReadsTheRunsOfTheHead(t *testing.T) {
	f := newFake(t, prRoutes(pullJSON(nil)))
	c := newClient(t, f)
	if _, err := c.CI(context.Background(), prKey, nil); err != nil {
		t.Fatal(err)
	}
	for _, r := range f.requests() {
		if strings.HasPrefix(r.URI, base+"/actions/runs") && r.URI != base+"/actions/runs?head_sha="+headSHA+"&per_page=100" {
			t.Errorf("runs listed with %s", r.URI)
		}
	}
}

func TestComputeCIReappliesIgnores(t *testing.T) {
	shared := ComputeCI([]CheckRun{done("codecov/patch", "failure"), done("test", "success")}, nil, nil)
	if shared.State != CIFailure {
		t.Fatalf("shared = %+v", shared)
	}
	if mine := ComputeCI(shared.Checks, shared.HeldRuns, []string{"codecov/patch"}); mine.State != CISuccess || len(mine.Checks) != 1 {
		t.Errorf("with ignores = %+v", mine)
	}
}

func requestedBy(login string, h int) map[string]any {
	return map[string]any{"event": "review_requested", "requested_reviewer": usr(login), "created_at": at(h)}
}

func requestedTeam(slug string, h int) map[string]any {
	return map[string]any{"event": "review_requested", "requested_team": map[string]any{"slug": slug}, "created_at": at(h)}
}

func TestReviewRequests(t *testing.T) {
	for _, tc := range []struct {
		name      string
		reviewers []any
		teams     []any
		timeline  []any
		include   bool
		now, ever bool
		last      int // hours, or -1 for never
	}{
		{"none", nil, nil, nil, true, false, false, -1},
		{"pending of me, any case", []any{usr("JGCHN")}, nil, []any{requestedBy("jgchn", 1)}, true, true, true, 1},
		{"pending of my team", nil, []any{map[string]any{"slug": "core"}}, []any{requestedTeam("core", 2)}, true, true, true, 2},
		{"pending of my team, teams off", nil, []any{map[string]any{"slug": "core"}}, []any{requestedTeam("core", 2)}, false, false, false, -1},
		{"pending of another team", nil, []any{map[string]any{"slug": "other"}}, []any{requestedTeam("other", 2)}, true, false, false, -1},
		// The team slug is in the repo's org: other-org/elsewhere is not inference-sim/elsewhere.
		{"same slug, other org", nil, nil, []any{requestedTeam("elsewhere", 2)}, true, false, false, -1},
		{"requested then removed", nil, nil, []any{requestedBy(owner, 1), map[string]any{"event": "review_request_removed", "requested_reviewer": usr(owner), "created_at": at(2)}}, true, false, true, 1},
		{"someone else's request", []any{usr("bob")}, nil, []any{requestedBy("bob", 3)}, true, false, false, -1},
		{"re-requested: the newest of mine", nil, nil, []any{requestedBy(owner, 1), requestedBy("bob", 5), requestedTeam("core", 4), requestedBy(owner, 3)}, true, false, true, 4},
		{"re-requested, teams off", nil, nil, []any{requestedBy(owner, 1), requestedTeam("core", 4), requestedBy(owner, 3)}, false, false, true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := prRoutes(pullJSON(map[string]any{"requested_reviewers": tc.reviewers, "requested_teams": tc.teams}))
			routes[base+"/issues/7/timeline"] = tc.timeline
			if tc.timeline == nil {
				routes[base+"/issues/7/timeline"] = []any{}
			}
			pr := snapshot(t, routes, SnapshotOptions{IncludeTeams: tc.include})
			var last time.Time
			if tc.last >= 0 {
				last = hours(tc.last)
			}
			if pr.RequestedNow != tc.now || pr.RequestedEver != tc.ever || !pr.LastRequestedAt.Equal(last) {
				t.Errorf("now %v ever %v last %v", pr.RequestedNow, pr.RequestedEver, pr.LastRequestedAt)
			}
		})
	}
}

func TestTeamsAreCachedForADay(t *testing.T) {
	f := newFake(t, prRoutes(pullJSON(nil)))
	c := newClient(t, f, func(o *Options) { o.TeamsToken = ghcore.TokenWrite })
	snap := func() {
		t.Helper()
		if _, err := c.PRSnapshot(context.Background(), prKey, SnapshotOptions{IncludeTeams: true}); err != nil {
			t.Fatal(err)
		}
	}
	snap()
	snap()
	if n := f.count("/user/teams"); n != 1 {
		t.Errorf("teams read %d times within a day", n)
	}
	c.clock.Advance(TeamsTTL)
	snap()
	if n := f.count("/user/teams"); n != 2 {
		t.Errorf("teams read %d times after a day", n)
	}
	for _, r := range f.requests() {
		if want := map[bool]string{true: "Bearer wtok", false: "Bearer rtok"}[r.URI == "/user/teams?per_page=100"]; r.Header.Get("Authorization") != want {
			t.Errorf("%s sent with %q", r.URI, r.Header.Get("Authorization"))
		}
	}
	teams, err := c.Teams(context.Background())
	if err != nil || !slices.Equal(teams, []string{"inference-sim/core", "other-org/elsewhere"}) {
		t.Errorf("Teams = %v, %v", teams, err)
	}

	// Without team requests, teams are never read.
	f2 := newFake(t, prRoutes(pullJSON(nil)))
	f2.set("/user/teams", status(403))
	c2 := newClient(t, f2)
	if _, err := c2.PRSnapshot(context.Background(), prKey, SnapshotOptions{}); err != nil || f2.count("/user/teams") != 0 {
		t.Errorf("without teams: %v, %d reads", err, f2.count("/user/teams"))
	}
}

func TestFailedTeamsRefreshKeepsTheLastGoodList(t *testing.T) {
	f := newFake(t, prRoutes(pullJSON(nil)))
	var reported []error
	c := newClient(t, f, func(o *Options) { o.OnTeamsError = func(err error) { reported = append(reported, err) } })
	ctx := context.Background()
	want := []string{"inference-sim/core", "other-org/elsewhere"}
	if teams, err := c.Teams(ctx); err != nil || !slices.Equal(teams, want) {
		t.Fatalf("Teams = %v, %v", teams, err)
	}
	c.clock.Advance(TeamsTTL)
	f.set("/user/teams", status(403))
	// The snapshot still succeeds, with the cached teams, and the failure is reported.
	if _, err := c.PRSnapshot(ctx, prKey, SnapshotOptions{IncludeTeams: true}); err != nil {
		t.Fatalf("snapshot with a failed teams refresh: %v", err)
	}
	if teams, _ := c.Teams(ctx); !slices.Equal(teams, want) {
		t.Errorf("Teams after a failed refresh = %v", teams)
	}
	if len(reported) != 1 || !IsForbidden(reported[0]) {
		t.Errorf("reported = %v", reported)
	}
	// It waits TeamsRetry before trying again.
	n := f.count("/user/teams")
	c.clock.Advance(TeamsRetry)
	c.Teams(ctx)
	if f.count("/user/teams") != n+1 || len(reported) != 2 {
		t.Errorf("retry: %d reads, %d reports", f.count("/user/teams")-n, len(reported))
	}

	// Before any good list, a failure gives no teams rather than an error.
	f2 := newFake(t, prRoutes(pullJSON(nil)))
	f2.set("/user/teams", status(403))
	c2 := newClient(t, f2)
	if teams, err := c2.Teams(ctx); err != nil || len(teams) != 0 {
		t.Errorf("first refresh failing: %v, %v", teams, err)
	}
}

func TestHumanActivity(t *testing.T) {
	cmt := func(u map[string]any, body string, h int) map[string]any {
		return map[string]any{"id": h, "user": u, "body": body, "created_at": at(h)}
	}
	for _, tc := range []struct {
		name     string
		reviews  []any
		comments []any
		inline   []any
		want     int // hours, or -1 for none
	}{
		{"nothing", nil, nil, nil, -1},
		{"my marked comment is Jingles'", nil, []any{cmt(usr(owner), "done\n\n"+marker(1), 3)}, nil, -1},
		{"a trailing blank line still ends with the marker", nil, []any{cmt(usr("JgChn"), "done\n"+marker(1)+"\n\n", 3)}, nil, -1},
		{"my own unmarked comment counts", nil, []any{cmt(usr(owner), "PTAL", 3)}, nil, 3},
		{"a marker from someone else is human", nil, []any{cmt(usr("mallory"), "x\n"+marker(1), 3)}, nil, 3},
		{"a marker not on the last line is human", nil, []any{cmt(usr(owner), marker(1)+"\nmore", 3)}, nil, 3},
		{"a quoted marker is human", nil, []any{cmt(usr(owner), "Quoting: "+marker(1), 3)}, nil, 3},
		{"bots by type and by login", nil, []any{cmt(bot("ci"), "x", 3), cmt(usr("renovate[bot]"), "x", 4), cmt(usr("dave"), "x", 1)}, nil, 1},
		{"a deleted user is human", nil, []any{cmt(nil, "x", 2)}, nil, 2},
		{
			"reviews: pending ones and marked ones are not activity",
			[]any{
				map[string]any{"id": 1, "user": usr(owner), "body": "x\n" + marker(1), "state": "COMMENTED", "submitted_at": at(5)},
				map[string]any{"id": 2, "user": usr(owner), "body": "draft", "state": "PENDING", "submitted_at": nil},
				map[string]any{"id": 3, "user": usr("bob"), "body": "", "state": "APPROVED", "submitted_at": at(2)},
			}, nil, nil, 2,
		},
		{
			"inline comments: marked, or of a marked review, are Jingles'",
			[]any{map[string]any{"id": 1, "user": usr(owner), "body": "x\n" + marker(1), "state": "COMMENTED", "submitted_at": at(1)}},
			nil,
			[]any{
				map[string]any{"id": 5, "user": usr(owner), "body": "in review", "created_at": at(6), "pull_request_review_id": 1},
				map[string]any{"id": 6, "user": usr(owner), "body": "reply\n" + marker(2), "created_at": at(5), "pull_request_review_id": 50},
				map[string]any{"id": 7, "user": usr("bob"), "body": "why?", "created_at": at(4), "pull_request_review_id": 51},
			},
			4,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := prRoutes(pullJSON(nil))
			for path, v := range map[string][]any{"/pulls/7/reviews": tc.reviews, "/issues/7/comments": tc.comments, "/pulls/7/comments": tc.inline} {
				if v != nil {
					routes[base+path] = v
				}
			}
			var want time.Time
			if tc.want >= 0 {
				want = hours(tc.want)
			}
			if pr := snapshot(t, routes, SnapshotOptions{}); !pr.HumanActivityAt.Equal(want) {
				t.Errorf("HumanActivityAt = %v, want %v", pr.HumanActivityAt, want)
			}
		})
	}
}

func TestMentioned(t *testing.T) {
	cmt := func(u map[string]any, body string, h int) map[string]any {
		return map[string]any{"id": h, "user": u, "body": body, "created_at": at(h)}
	}
	for _, tc := range []struct {
		name     string
		reviews  []any
		comments []any
		inline   []any
		want     int // hours, or -1 for none
	}{
		{"no mention", nil, []any{cmt(usr("bob"), "lgtm", 3)}, nil, -1},
		{"a mention of me, any case", nil, []any{cmt(usr("bob"), "@jgchn can you look?", 3), cmt(usr("bob"), "thanks", 4)}, nil, 3},
		{"someone else's mention", nil, []any{cmt(usr("bob"), "@carol can you look?", 3)}, nil, -1},
		{"inside a word, a path, or code", nil, []any{cmt(usr("bob"), "a@JGCHN x/@JGCHN `@JGCHN`", 3)}, nil, -1},
		{"my own mention", nil, []any{cmt(usr(owner), "note to @JGCHN", 3)}, nil, -1},
		{"a bot's mention", nil, []any{cmt(bot("ci"), "@JGCHN failed", 3)}, nil, -1},
		{
			"a review body and an inline comment",
			[]any{map[string]any{"id": 1, "user": usr("bob"), "body": "@JGCHN?", "state": "COMMENTED", "submitted_at": at(2)}},
			nil,
			[]any{map[string]any{"id": 5, "user": usr("carol"), "body": "cc @JGCHN", "created_at": at(5), "pull_request_review_id": 9}},
			5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			routes := prRoutes(pullJSON(nil))
			for path, v := range map[string][]any{"/pulls/7/reviews": tc.reviews, "/issues/7/comments": tc.comments, "/pulls/7/comments": tc.inline} {
				if v != nil {
					routes[base+path] = v
				}
			}
			var want time.Time
			if tc.want >= 0 {
				want = hours(tc.want)
			}
			if pr := snapshot(t, routes, SnapshotOptions{}); !pr.MentionedAt.Equal(want) {
				t.Errorf("MentionedAt = %v, want %v", pr.MentionedAt, want)
			}
		})
	}
}

func TestIssueSnapshot(t *testing.T) {
	key := Ref{Repo: repo, Number: 5}
	routes := map[string]any{
		base + "/issues/5": map[string]any{
			"node_id": "I_5", "number": 5, "title": "Crash on start", "user": usr("frank"),
			"state": "closed", "state_reason": "not_planned",
			"labels":     []any{map[string]any{"name": "bug"}, map[string]any{"name": "triage"}},
			"assignees":  []any{usr(owner), usr("erin")},
			"created_at": at(0), "updated_at": at(9), "closed_at": at(8), "closed_by": usr(owner),
		},
		base + "/issues/5/comments": []any{
			map[string]any{"id": 1, "user": usr("erin"), "body": "same here", "created_at": at(2)},
			map[string]any{"id": 2, "user": usr(owner), "body": "Closing.\n\n<!-- issue-reviewer run=4 -->", "created_at": at(3)},
			map[string]any{"id": 3, "user": usr("stale[bot]"), "body": "stale", "created_at": at(4)},
			// My own comment, not Jingles', is a person's follow-up too.
			map[string]any{"id": 4, "user": usr(owner), "body": "Still seeing this on main.", "created_at": at(5)},
		},
	}
	c := newClient(t, newFake(t, routes))
	is, err := c.IssueSnapshot(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if is.Repo != repo || is.Number != 5 || is.NodeID != "I_5" || is.Title != "Crash on start" || is.AuthorLogin != "frank" ||
		is.State != "closed" || is.StateReason != "not_planned" ||
		!slices.Equal(is.Labels, []string{"bug", "triage"}) || !slices.Equal(is.Assignees, []string{owner, "erin"}) ||
		!is.HumanActivityAt.Equal(hours(5)) || !is.CreatedAt.Equal(hours(0)) || !is.UpdatedAt.Equal(hours(9)) ||
		!is.ClosedAt.Equal(hours(8)) || is.ClosedBy != owner {
		t.Errorf("IssueSnapshot = %+v", is)
	}

	if is.BodyHash != bodyHash("") || len(is.Asks) != 0 {
		t.Errorf("body hash %q, asks %v: want the empty body's hash and no asks", is.BodyHash, is.Asks)
	}

	snap, err := c.Snapshot(context.Background(), ghcore.KindIssue, key, SnapshotOptions{})
	if err != nil || snap.Key().Kind != ghcore.KindIssue || RefOf(snap.Key()) != key {
		t.Errorf("Snapshot = %v, %v", snap, err)
	}

	// The issues endpoint answers for PRs too; an issue snapshot of one is a mistake.
	routes[base+"/issues/5"].(map[string]any)["pull_request"] = map[string]any{"url": "u"}
	c = newClient(t, newFake(t, routes))
	if _, err := c.IssueSnapshot(context.Background(), key); err == nil {
		t.Error("a PR made an issue snapshot")
	}
}

// The body hash shows edits, and each agent's newest marked comment that mentions
// someone but me is its ask, with GitHub's reaction counts.
func TestIssueSnapshotBodyHashAndAsks(t *testing.T) {
	key := Ref{Repo: repo, Number: 6}
	ask := func(id int, body string, h int, plus, minus float64) map[string]any {
		return map[string]any{"id": id, "user": usr(owner), "body": body, "created_at": at(h),
			"reactions": map[string]any{"url": "u", "total_count": plus + minus, "+1": plus, "-1": minus, "heart": 0}}
	}
	issue := map[string]any{"node_id": "I_6", "title": "T", "body": "first", "user": usr("frank"),
		"state": "open", "created_at": at(0), "updated_at": at(9)}
	routes := map[string]any{
		base + "/issues/6": issue,
		base + "/issues/6/comments": []any{
			ask(1, "Could I assign this to you, @erin?\n\n<!-- issue-reviewer run=1 call=1 -->", 1, 0, 1),
			ask(2, "Could I assign this to you, @Gus? cc @"+owner+"\n\n<!-- issue-reviewer run=2 call=1 -->", 2, 1, 0),
			ask(3, "Over to @"+owner+".\n\n<!-- issue-reviewer run=3 call=1 -->", 3, 0, 0), // only me: no ask
			ask(4, "@gus said yes, `@notme`, a@b.c", 4, 0, 0),                              // unmarked: a person's
			ask(5, "Question for @erin.\n\n<!-- issue-implementer run=7 call=1 -->", 5, 0, 0),
		},
	}
	is, err := newClient(t, newFake(t, routes)).IssueSnapshot(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]Ask{
		"issue-reviewer":    {CommentID: 2, Mentions: []string{"Gus"}, CreatedAt: hours(2), Reactions: map[string]int{"+1": 1}},
		"issue-implementer": {CommentID: 5, Mentions: []string{"erin"}, CreatedAt: hours(5), Reactions: map[string]int{}},
	}
	if !reflect.DeepEqual(is.Asks, want) {
		t.Errorf("asks = %+v, want %+v", is.Asks, want)
	}
	cel := is.CEL()["asks"].(map[string]any)["issue-reviewer"].(map[string]any)
	if r := cel["reactions"].(map[string]any); r["+1"] != int64(1) || r["-1"] != int64(0) || r["eyes"] != int64(0) {
		t.Errorf("CEL reactions = %v, want every content counted", r)
	}

	issue["body"] = "edited"
	edited, err := newClient(t, newFake(t, routes)).IssueSnapshot(context.Background(), key)
	if err != nil {
		t.Fatal(err)
	}
	if is.BodyHash == "" || edited.BodyHash == is.BodyHash || edited.CEL()["body_hash"] != edited.BodyHash {
		t.Errorf("body hashes %q then %q: an edit must change it", is.BodyHash, edited.BodyHash)
	}
}

func TestSnapshotByKind(t *testing.T) {
	c := newClient(t, newFake(t, prRoutes(pullJSON(nil))))
	snap, err := c.Snapshot(context.Background(), ghcore.KindPR, prKey, SnapshotOptions{})
	if err != nil || snap.Version() != headSHA {
		t.Errorf("Snapshot = %v, %v", snap, err)
	}
	if _, err := c.Snapshot(context.Background(), "discussion", prKey, SnapshotOptions{}); err == nil {
		t.Error("an unknown kind was snapshotted")
	}
}

func TestSnapshotCostsNothingWhenUnchanged(t *testing.T) {
	// Every read is a conditional GET, so an unchanged PR answers 304s.
	routes := prRoutes(pullJSON(nil))
	for path, v := range routes {
		routes[path] = etagged(func() string { return `"same"` }, func() any { return v })
	}
	f := newFake(t, routes)
	c := newClient(t, f)
	for range 2 {
		if _, err := c.PRSnapshot(context.Background(), prKey, SnapshotOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	reqs := f.requests()
	for _, r := range reqs[len(reqs)/2:] {
		if r.Header.Get("If-None-Match") != `"same"` {
			t.Errorf("%s was not conditional", r.URI)
		}
	}
}

func TestPRMoved(t *testing.T) {
	p := map[string]any{"number": 7, "state": "open", "updated_at": at(2), "head": map[string]any{"sha": "a1"}, "mergeable": true}
	f := newFake(t, map[string]any{"/repos/" + repo + "/pulls/7": p})
	c := newClient(t, f)
	prev := &PR{Repo: repo, Number: 7, HeadSHA: "a1", UpdatedAt: hours(2), Mergeable: "MERGEABLE"}
	for _, tc := range []struct {
		name  string
		field string
		value any
		want  bool
	}{
		{"as stored", "", nil, false},
		{"mergeable unknown", "mergeable", nil, false},
		{"base moved into a conflict", "mergeable", false, true},
		{"pushed", "head", map[string]any{"sha": "a2"}, true},
		{"edited", "updated_at", at(3), true},
	} {
		old := p[tc.field]
		if tc.field != "" {
			p[tc.field] = tc.value
		}
		if got, err := c.PRMoved(context.Background(), prev); err != nil || got != tc.want {
			t.Errorf("%s: PRMoved = %v, %v; want %v", tc.name, got, err, tc.want)
		}
		if tc.field != "" {
			p[tc.field] = old
		}
	}
}
