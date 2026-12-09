package scopetest

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghconf"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/adapters/github/markers"
)

const (
	r       = "/repos/" + repo
	prPath  = r + "/pulls/42"
	isPath  = r + "/issues/7"
	resolve = `mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { isResolved } } }`
)

// threadComment is a GraphQL review comment; a Jingles one sits in a marked review.
func threadComment(id int, login, body string, jingles bool) map[string]any {
	review := "LGTM"
	if jingles {
		review = marked("Review", "pr-reviewer")
	}
	return map[string]any{"databaseId": id, "author": map[string]any{"login": login}, "body": body,
		"pullRequestReview": map[string]any{"body": review}}
}

func page(nodes ...any) map[string]any {
	if nodes == nil {
		nodes = []any{}
	}
	return map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": nodes}
}

func TestScopeOwn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		jingles bool
		moved   bool
		refused string
	}{
		{"a Jingles thread", true, false, ""},
		{"a person's thread", false, false, "scope own does not allow"},
		{"the head moved", true, true, "scope own does not allow"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.gh.node("T_1", "PullRequestReviewThread", prNum)
			h.gh.onGraphQL("comments(first:1)", map[string]any{"node": map[string]any{
				"comments": page(threadComment(1, owner, "**Blocking** x", tc.jingles))}})
			h.gh.onGraphQL("resolveReviewThread", map[string]any{"resolveReviewThread": map[string]any{"thread": map[string]any{"isResolved": true}}})
			token, _ := h.run("pr-reviewer")
			if tc.moved {
				h.pr("alice").HeadSHA = head2
			}
			res := h.gql(token, resolve, map[string]any{"id": "T_1"})
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
}

func TestScopeFixerReactable(t *testing.T) {
	comment := func(id int, login, typ, body, pr string) map[string]any {
		return map[string]any{"id": id, "user": map[string]any{"login": login, "type": typ}, "body": body,
			"issue_url": "https://api.github.com/repos/" + repo + "/issues/" + pr}
	}
	for _, tc := range []struct {
		name    string
		comment map[string]any
		content string
		moved   bool
		refused string
	}{
		{"a reviewer's comment", comment(4, "bob", "User", "Agree", "42"), "+1", false, ""},
		{"eyes", comment(4, "bob", "User", "Why?", "42"), "eyes", false, ""},
		{"heart", comment(4, "bob", "User", "Pushed a fix", "42"), "heart", false, ""},
		{"rocket after a push", comment(4, "bob", "User", "Landed", "42"), "rocket", true, ""},
		{"a thumbs-down", comment(4, "bob", "User", "Agree", "42"), "-1", false, "scope fixer-reactable"},
		{"another PR's comment", comment(4, "bob", "User", "Agree", "421"), "+1", false, "not this run's subject"},
		{"a bot", comment(6, "ci-bot[bot]", "Bot", "Coverage", "42"), "+1", false, "scope fixer-reactable"},
		{"my own comment", comment(7, owner, "User", "Note", "42"), "+1", false, "scope fixer-reactable"},
		{"Jingles' comment", comment(8, owner, "User", marked("x", "pr-reviewer"), "42"), "+1", false, "scope fixer-reactable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := h.pr(owner)
			path := r + "/issues/comments/" + strconv.Itoa(tc.comment["id"].(int))
			h.gh.on("GET "+path, tc.comment)
			h.gh.on("POST "+path+"/reactions", map[string]any{"id": 1, "content": tc.content})
			token, _ := h.run("pr-fixer")
			if tc.moved {
				p.HeadSHA = head2
			}
			res := h.do(token, "POST", path+"/reactions", map[string]any{"content": tc.content})
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}

	// At most 5 a run.
	h := newHarness(t)
	h.pr(owner)
	path := r + "/issues/comments/4"
	h.gh.on("GET "+path, comment(4, "bob", "User", "Agree", "42"))
	h.gh.on("POST "+path+"/reactions", map[string]any{"id": 1, "content": "+1"})
	token, _ := h.run("pr-fixer")
	for i := 0; i < 5; i++ {
		wantOK(t, "reaction "+strconv.Itoa(i+1), h.do(token, "POST", path+"/reactions", map[string]any{"content": "+1"}))
	}
	wantRefused(t, "a sixth reaction", h.do(token, "POST", path+"/reactions", map[string]any{"content": "+1"}), "may succeed 5 times")
}

func TestScopeReactable(t *testing.T) {
	// Thread 1 is Jingles': alice (the PR author) replied in it with comment 3.
	thread := map[string]any{"comments": page(threadComment(1, owner, "**Should fix** y", true), threadComment(3, "alice", "Fixed", false))}
	comment := func(id int, login, typ, body string) map[string]any {
		return map[string]any{"id": id, "user": map[string]any{"login": login, "type": typ}, "body": body,
			"pull_request_url": "https://api.github.com/repos/" + repo + "/pulls/42",
			"issue_url":        "https://api.github.com/repos/" + repo + "/issues/42"}
	}
	for _, tc := range []struct {
		name, route string
		comment     map[string]any
		content     string
		refused     string
	}{
		{"the author's reply in a Jingles thread", "pulls", comment(3, "alice", "User", "Fixed"), "+1", ""},
		{"another reviewer's comment", "issues", comment(4, "bob", "User", "Agree"), "+1", ""},
		{"eyes", "issues", comment(4, "bob", "User", "PTAL"), "eyes", ""},
		{"rocket", "pulls", comment(3, "alice", "User", "Follow-up merged"), "rocket", ""},
		{"heart", "pulls", comment(3, "alice", "User", "Added a test"), "heart", ""},
		{"a laugh", "issues", comment(4, "bob", "User", "Ha"), "laugh", "scope reactable"},
		{"the author's comment elsewhere", "issues", comment(5, "alice", "User", "Thoughts?"), "+1", "scope reactable"},
		{"a thumbs-down", "issues", comment(4, "bob", "User", "Agree"), "-1", "scope reactable"},
		{"a bot", "issues", comment(6, "ci-bot[bot]", "Bot", "Coverage"), "+1", "scope reactable"},
		{"my own comment", "issues", comment(7, owner, "User", "Note"), "+1", "scope reactable"},
		{"Jingles' comment", "pulls", comment(1, owner, "User", marked("x", "pr-reviewer")), "+1", "scope reactable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			id := tc.comment["id"].(int)
			path := r + "/" + tc.route + "/comments/" + strconv.Itoa(id)
			h.gh.on("GET "+path, tc.comment)
			h.gh.on("POST "+path+"/reactions", map[string]any{"id": 1, "content": tc.content})
			h.gh.onGraphQL("reviewThreads(first:100){ pageInfo", map[string]any{"node": map[string]any{"reviewThreads": page(thread)}})
			token, _ := h.run("pr-reviewer")
			res := h.do(token, "POST", path+"/reactions", map[string]any{"content": tc.content})
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
}

func TestScopeWhenGreen(t *testing.T) {
	thread := func(resolved bool, body string) map[string]any {
		return map[string]any{"isResolved": resolved, "comments": page(threadComment(1, owner, body, true))}
	}
	for _, tc := range []struct {
		name      string
		author    string
		ci        string
		mergeable string
		threads   []any
		approved  []any
		edit      func(string) string
		refused   string
	}{
		{name: "green and clean"},
		{name: "no checks", ci: ghclient.CINone},
		{name: "an open nit", threads: []any{thread(false, "**Nit (optional)** z"), thread(true, "**Blocking** x")}},
		{name: "an open finding", threads: []any{thread(false, "**Should fix** y")}, refused: "scope when-green"},
		{name: "runs awaiting approval", ci: ghclient.CIAwaitingApproval, refused: "scope when-green"},
		{name: "red CI", ci: ghclient.CIFailure, refused: "scope when-green"},
		{name: "a conflict", mergeable: "CONFLICTING", refused: "scope when-green"},
		{name: "my own PR", author: owner, refused: "scope when-green"},
		{name: "already approved", approved: []any{map[string]any{"author": map[string]any{"login": owner},
			"body": marked("Ready", "pr-reviewer"), "commit": map[string]any{"oid": head}}}, refused: "scope when-green"},
		{name: "approvals off", edit: func(s string) string { return strings.Replace(s, "approve: true", "approve: false", 1) }, refused: "scope when-green"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var edits []func(string) string
			if tc.edit != nil {
				edits = append(edits, tc.edit)
			}
			h := newHarness(t, edits...)
			author := or(tc.author, "alice")
			h.pr(author)
			if tc.ci != "" {
				h.snaps.ci = ghclient.CI{State: tc.ci}
			}
			h.gh.onGraphQL("headRefOid mergeable", map[string]any{"node": map[string]any{
				"headRefOid": head, "mergeable": or(tc.mergeable, "MERGEABLE"), "author": map[string]any{"login": author},
				"reviewThreads": page(tc.threads...), "reviews": page(tc.approved...)}})
			token, _ := h.run("pr-reviewer")
			res := h.do(token, "POST", prPath+"/reviews", map[string]any{"event": "APPROVE", "commit_id": head, "body": "Ready."})
			if tc.refused == "" {
				wantOK(t, tc.name, res)
				if len(h.reviews.got) != 1 {
					t.Errorf("review delivery got %d reviews, want 1", len(h.reviews.got))
				}
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}

	// The same review as a comment needs no scope.
	h := newHarness(t)
	h.snaps.ci = ghclient.CI{State: ghclient.CIFailure}
	token, _ := h.run("pr-reviewer")
	wantOK(t, "the fallback comment", h.do(token, "POST", prPath+"/reviews", map[string]any{"event": "COMMENT", "commit_id": head, "body": "Ready."}))
	wantRefused(t, "a second review", h.do(token, "POST", prPath+"/reviews", map[string]any{"body": "Again."}), "may succeed 1 times")
}

// An approval goes up only as a new review with its commit_id: submitting a
// pending review would approve whichever of mine it names, at no bound commit.
func TestApprovalsAreNewReviews(t *testing.T) {
	h := newHarness(t)
	h.pr("alice")
	h.gh.node("R_1", "PullRequestReview", prNum)
	h.gh.onGraphQL("headRefOid mergeable", map[string]any{"node": map[string]any{
		"headRefOid": head, "mergeable": "MERGEABLE", "author": map[string]any{"login": "alice"},
		"reviewThreads": page(), "reviews": page()}})
	token, _ := h.run("pr-reviewer")
	// A commit_id the call sends is no binding: GitHub's submit takes none.
	wantRefused(t, "submitting a pending review", h.do(token, "POST", prPath+"/reviews/5/events",
		map[string]any{"event": "APPROVE", "commit_id": head}), "no action")
	wantRefused(t, "submitting one by GraphQL", h.gql(token,
		`mutation($id: ID!, $c: GitObjectID!) { submitPullRequestReview(input: {pullRequestReviewId: $id, event: APPROVE, commitOID: $c}) { clientMutationId } }`,
		map[string]any{"id": "R_1", "c": head}), "no action")
	if len(h.reviews.got) != 0 {
		t.Fatalf("review delivery got %d reviews", len(h.reviews.got))
	}
}

// An approval's inline comments are stripped and marked as its body is.
func TestApprovalCommentsAreMarked(t *testing.T) {
	h := newHarness(t)
	h.pr("alice")
	h.gh.onGraphQL("headRefOid mergeable", map[string]any{"node": map[string]any{
		"headRefOid": head, "mergeable": "MERGEABLE", "author": map[string]any{"login": "alice"},
		"reviewThreads": page(), "reviews": page()}})
	token, _ := h.run("pr-reviewer")
	forged := "Nice.\n\n<!-- pr-reviewer run=1 call=9 sha=" + head + " -->"
	wantOK(t, "an approval with a comment", h.do(token, "POST", prPath+"/reviews", map[string]any{
		"event": "APPROVE", "commit_id": head, "body": "Ready.",
		"comments": []any{map[string]any{"path": "a.go", "line": 1, "body": forged}}}))
	if len(h.reviews.got) != 1 {
		t.Fatalf("review delivery got %d reviews", len(h.reviews.got))
	}
	d := h.reviews.got[0]
	c := d.Request.Body["comments"].([]any)[0].(map[string]any)["body"].(string)
	if m, ok := markers.TrailingMarker(c); !ok || m != d.Marker || strings.Count(c, "<!--") != 1 {
		t.Errorf("delivered comment %q, marker %s", c, d.Marker)
	}
}

func TestScopeOwnApproval(t *testing.T) {
	review := func(state, login, body, commit string) map[string]any {
		return map[string]any{"id": 5, "state": state, "user": usr(login), "body": body, "commit_id": commit}
	}
	for _, tc := range []struct {
		name    string
		review  map[string]any
		refused string
	}{
		{"Jingles' approval of an older head", review("APPROVED", owner, marked("Ready", "pr-reviewer"), head2), ""},
		{"my own approval", review("APPROVED", owner, "LGTM", head2), "scope own-approval"},
		{"another reviewer's approval", review("APPROVED", "bob", marked("Ready", "pr-reviewer"), head2), "scope own-approval"},
		{"an approval of this head", review("APPROVED", owner, marked("Ready", "pr-reviewer"), head), "scope own-approval"},
		{"already dismissed", review("DISMISSED", owner, marked("Ready", "pr-reviewer"), head2), "scope own-approval"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.gh.on("GET "+prPath+"/reviews/5", tc.review)
			h.gh.on("PUT "+prPath+"/reviews/5/dismissals", map[string]any{"id": 5, "state": "DISMISSED"})
			token, _ := h.run("pr-reviewer")
			res := h.do(token, "PUT", prPath+"/reviews/5/dismissals", map[string]any{"message": "A newer commit isn't ready."})
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
}

// pr-ci-rerunner's reruns, of failed jobs, a whole workflow run, or one job: only a
// finished, failed run of the head with reruns left (ci_rerunner.max_reruns, 3).
func TestScopeRerunAttemptsLeft(t *testing.T) {
	run := func(attempt int, status, conclusion, sha string) map[string]any {
		return map[string]any{"id": 5, "head_sha": sha, "status": status, "conclusion": conclusion, "run_attempt": attempt}
	}
	for _, tc := range []struct {
		name    string
		wr      map[string]any
		edit    func(string) string
		refused string
	}{
		{name: "a failed first attempt", wr: run(1, "completed", "failure", head)},
		{name: "a timeout", wr: run(2, "completed", "timed_out", head)},
		{name: "canceled", wr: run(1, "completed", "cancelled", head)},
		{name: "the last rerun", wr: run(3, "completed", "failure", head)},
		{name: "reruns used up", wr: run(4, "completed", "failure", head), refused: "scope run-attempts-left"},
		{name: "still running", wr: run(1, "in_progress", "", head), refused: "scope run-attempts-left"},
		{name: "it passed", wr: run(1, "completed", "success", head), refused: "scope run-attempts-left"},
		{name: "reruns off", wr: run(1, "completed", "failure", head), refused: "scope run-attempts-left",
			edit: func(s string) string { return s + "agent_settings: { ci_rerunner: { max_reruns: 0 } }\n" }},
		{name: "another head", wr: run(1, "completed", "failure", head2), refused: "not this run's head"},
	} {
		for _, path := range []string{"/actions/runs/5/rerun-failed-jobs", "/actions/runs/5/rerun", "/actions/jobs/5/rerun"} {
			t.Run(tc.name+" "+path, func(t *testing.T) {
				var edits []func(string) string
				if tc.edit != nil {
					edits = append(edits, tc.edit)
				}
				h := newHarness(t, edits...)
				h.pr(owner)
				h.gh.on("GET "+r+"/actions/runs/5", tc.wr)
				h.gh.on("GET "+r+"/actions/jobs/5", tc.wr)
				h.gh.on("POST "+r+path, map[string]any{})
				token, _ := h.run("pr-ci-rerunner")
				res := h.do(token, "POST", r+path, nil)
				refused := tc.refused
				if strings.Contains(path, "/jobs/") {
					refused = strings.Replace(refused, "run-attempts-left", "job-attempts-left", 1)
				}
				if refused == "" {
					wantOK(t, tc.name, res)
				} else {
					wantRefused(t, tc.name, res, refused)
				}
			})
		}
	}
	// The fixer no longer reruns CI.
	h := newHarness(t)
	h.pr(owner)
	token, _ := h.run("pr-fixer")
	wantRefused(t, "the fixer", h.do(token, "POST", r+"/actions/runs/5/rerun-failed-jobs", nil), "not granted to pr-fixer")
}

// The script agents' reads, as assigner.py and ci_approver.py make them: the
// discussion query on a watched repo, a search with repo:, and the repo-less user
// reads, which need target: repo in their grant entries.
func TestScriptAgentsReads(t *testing.T) {
	const discussion = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) { issueOrPullRequest(number: $number) { __typename
    ... on Issue { author { login } assignees(first: 100) { nodes { login } } participants(first: 100) { nodes { login } } }
    ... on PullRequest { author { login } assignees(first: 100) { nodes { login } } participants(first: 100) { nodes { login } } } } } }`
	h := newHarness(t)
	h.pr("alice").RequestedEver = false
	h.gh.onGraphQL("issueOrPullRequest", map[string]any{"repository": map[string]any{"issueOrPullRequest": map[string]any{"__typename": "Issue"}}})
	h.gh.on("GET /search/issues", map[string]any{"items": []any{}})
	h.gh.on("GET /user/teams", []any{})
	h.gh.on("GET /users/alice", map[string]any{"login": "alice"})
	token, _ := h.run("pr-assigner")
	owner, name, _ := strings.Cut(repo, "/")
	wantOK(t, "the discussion query", h.gql(token, discussion, map[string]any{"owner": owner, "name": name, "number": 7}))
	wantOK(t, "the reviewed-by search", h.do(token, "GET", "/search/issues?q="+url.QueryEscape("repo:"+repo+" is:pr reviewed-by:"+owner)+"&per_page=100", nil))
	wantRefused(t, "a search of every repo", h.do(token, "GET", "/search/issues?q="+url.QueryEscape("is:pr reviewed-by:"+owner), nil), "repo:")

	for _, tc := range []struct{ agent, action, path string }{
		{"pr-assigner", "user.teams.read", "/user/teams"},
		{"pr-ci-approver", "user.read", "/users/alice"},
	} {
		h.snaps.snap.(*ghclient.PR).RequestedEver = tc.agent == "pr-ci-approver" // each one's subjects
		token, _ := h.run(tc.agent)
		if e := h.Config().Grant(tc.agent, "github").ReadEntry(tc.action); e.Target != ghconf.TargetRepo {
			// Until assigner-ci-approver.yaml gives the entry target: repo, the
			// read is refused, as a read naming no repo must be.
			wantRefused(t, tc.path+" without target: repo", h.do(token, "GET", tc.path, nil), "target: repo")
			e.Target = ghconf.TargetRepo
		}
		wantOK(t, tc.path, h.do(token, "GET", tc.path, nil))
	}
}

// The fixer acts only on my PRs, and the reviewer only reviews.
func TestGrantsBindAgents(t *testing.T) {
	h := newHarness(t)
	token, _ := h.run("pr-fixer")
	wantRefused(t, "the fixer on alice's PR", h.do(token, "POST", r+"/issues/42/comments", map[string]any{"body": "hi"}), "outside pr-fixer's grant")

	h = newHarness(t)
	h.pr(owner)
	h.gh.on("POST "+r+"/issues/42/comments", map[string]any{"id": 9})
	token, _ = h.run("pr-fixer")
	wantOK(t, "the fixer's PR comment", h.do(token, "POST", r+"/issues/42/comments", map[string]any{"body": "Done."}))
	wantRefused(t, "a second PR comment", h.do(token, "POST", r+"/issues/42/comments", map[string]any{"body": "Again."}), "may succeed 1 times")
	wantRefused(t, "the fixer reviewing", h.do(token, "POST", prPath+"/reviews", map[string]any{"body": "b"}), "not granted")

	h = newHarness(t)
	token, _ = h.run("pr-reviewer")
	wantRefused(t, "the reviewer commenting", h.do(token, "POST", r+"/issues/42/comments", map[string]any{"body": "b"}), "not granted")
	wantRefused(t, "the reviewer pushing", h.do(token, http.MethodPost, "/github"+ghcore.PushPath, map[string]any{"commit": head2}), "not granted")

	h = newHarness(t)
	h.issue("frank")
	token, _ = h.run("issue-implementer")
	wantRefused(t, "the implementer on an issue I'm not assigned", h.do(token, "POST", isPath+"/comments", map[string]any{"body": "b"}), "outside issue-implementer's grant")

	h = newHarness(t)
	h.issue("frank").Labels = []string{"wontfix"}
	token, _ = h.run("issue-reviewer")
	wantRefused(t, "the reviewer on a skipped label", h.do(token, "POST", isPath+"/comments", map[string]any{"body": "b"}), "outside issue-reviewer's grant")
}

// The fixer lists a run's artifacts and reads one (for /artifact-file), on
// my PR; the reviewer, which commits nothing, reads none.
func TestFixerReadsArtifacts(t *testing.T) {
	h := newHarness(t)
	h.pr(owner)
	h.gh.on("GET "+r+"/actions/runs/5/artifacts", map[string]any{"artifacts": []any{}})
	h.gh.on("GET "+r+"/actions/artifacts/9", map[string]any{"id": 9})
	token, _ := h.run("pr-fixer")
	wantOK(t, "the run's artifacts", h.do(token, "GET", r+"/actions/runs/5/artifacts", nil))
	wantOK(t, "one artifact", h.do(token, "GET", r+"/actions/artifacts/9", nil))
	if e := h.Config().Grant("pr-fixer", "github").ReadEntry("actions.artifacts.read"); e == nil {
		t.Error("pr-fixer has no actions.artifacts.read")
	}

	h = newHarness(t)
	h.pr(owner)
	token, _ = h.run("pr-reviewer")
	wantRefused(t, "the reviewer reading an artifact", h.do(token, "GET", r+"/actions/artifacts/9", nil), "not granted")
}

// The issue agents read other issues and PRs of the repo by number, and public
// repos outside the watched ones within their budget, as today's gh_get.py lets
// them; the PR agents read neither.
func TestIssueAgentsReadByNumberAndPublicRepos(t *testing.T) {
	for _, agent := range []string{"issue-reviewer", "issue-implementer"} {
		h := newHarness(t)
		h.issue("frank", owner)
		h.gh.on("GET "+r+"/issues/3", map[string]any{"number": 3, "user": map[string]any{"login": "erin"}, "state": "open"})
		h.gh.on("GET "+r+"/pulls/4", map[string]any{"number": 4})
		h.gh.on("GET /repos/vllm-project/vllm/issues/9", map[string]any{"number": 9})
		token, _ := h.run(agent)
		wantOK(t, agent+" reading another issue", h.do(token, "GET", r+"/issues/3", nil))
		wantOK(t, agent+" reading a PR", h.do(token, "GET", r+"/pulls/4", nil))
		vllm := "/repos/vllm-project/vllm/issues/9"
		for i := 0; i < 30; i++ {
			wantOK(t, agent+" reading vLLM", h.do(token, "GET", vllm, nil))
		}
		wantRefused(t, agent+" over its public reads", h.do(token, "GET", vllm, nil), "may succeed 30 times")
	}
	h := newHarness(t)
	h.gh.on("GET "+r+"/pulls/4", map[string]any{"number": 4})
	token, _ := h.run("pr-reviewer")
	wantRefused(t, "the reviewer reading another PR", h.do(token, "GET", r+"/pulls/4", nil), "not this run's subject")
	wantRefused(t, "the reviewer reading vLLM", h.do(token, "GET", "/repos/vllm-project/vllm/issues/9", nil), "not granted")
}

func TestScopeFewMentions(t *testing.T) {
	for _, tc := range []struct {
		name    string
		body    map[string]any
		refused string
	}{
		{"three mentions", map[string]any{"body": "@a, @b, and @c wrote this; mail x@y.z or see `@d`."}, ""},
		{"four mentions", map[string]any{"body": "@a @b @c @d"}, "scope few-mentions"},
		{"four on lines", map[string]any{"body": "cc\n@a\n@b\n@c\n@d"}, "scope few-mentions"},
		{"another field", map[string]any{"body": "hi", "title": "x"}, "scope few-mentions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.issue("frank")
			h.gh.on("POST "+isPath+"/comments", map[string]any{"id": 55})
			token, _ := h.run("issue-reviewer")
			res := h.do(token, "POST", isPath+"/comments", tc.body)
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
}

// The fixer edits its PR's description once a run, and files one follow-up issue
// that links back to the PR.
func TestFixerDescribesAndFilesFollowUp(t *testing.T) {
	h := newHarness(t)
	h.pr(owner)
	h.gh.on("PATCH "+prPath, map[string]any{"number": 42})
	h.gh.on("POST "+r+"/issues", map[string]any{"number": 50})
	h.gh.on("GET "+r+"/issues", []any{})
	token, run := h.run("pr-fixer")
	wantOK(t, "listing open issues", h.do(token, "GET", r+"/issues", nil))
	wantOK(t, "the description", h.do(token, "PATCH", prPath, map[string]any{"body": "Refs #7"}))
	if got := h.last(run); got.Marker == "" {
		t.Errorf("the description carries no marker: %+v", got)
	}
	wantRefused(t, "a second edit", h.do(token, "PATCH", prPath, map[string]any{"body": "Again"}), "may succeed 1 times")
	for _, tc := range []struct {
		name string
		body map[string]any
	}{
		{"no link back", map[string]any{"title": "t", "body": "Later."}},
		{"another PR's link", map[string]any{"title": "t", "body": "From #421."}},
		{"four mentions", map[string]any{"title": "t", "body": "From #42. @a @b @c @d"}},
		{"labels", map[string]any{"title": "t", "body": "From #42.", "labels": []string{"bug"}}},
		{"no title", map[string]any{"body": "From #42."}},
	} {
		wantRefused(t, tc.name, h.do(token, "POST", r+"/issues", tc.body), "scope follow-up")
	}
	wantOK(t, "the follow-up", h.do(token, "POST", r+"/issues", map[string]any{"title": "t", "body": "Left out of #42."}))
	wantRefused(t, "a second follow-up", h.do(token, "POST", r+"/issues", map[string]any{"title": "u", "body": "Also #42."}), "may succeed 1 times")

	token, _ = h.run("pr-reviewer")
	wantRefused(t, "the reviewer's edit", h.do(token, "PATCH", prPath, map[string]any{"body": "b"}), "not granted")
}

func TestScopeStale(t *testing.T) {
	reopen := map[string]any{"event": "reopened", "actor": usr("frank")}
	for _, tc := range []struct {
		name     string
		comment  bool
		timeline []any
		body     map[string]any
		refused  string
	}{
		{"closed with evidence", true, []any{reopen}, map[string]any{"state": "closed", "state_reason": "completed"}, ""},
		{"not planned", true, nil, map[string]any{"state": "closed", "state_reason": "not_planned"}, ""},
		{"no comment first", false, nil, map[string]any{"state": "closed", "state_reason": "completed"}, "scope stale"},
		{"reopened twice", true, []any{reopen, reopen}, map[string]any{"state": "closed", "state_reason": "completed"}, "scope stale"},
		{"Jingles' own reopen does not count", true, []any{reopen, map[string]any{"event": "reopened", "actor": usr(owner)}},
			map[string]any{"state": "closed", "state_reason": "completed"}, ""},
		{"no reason", true, nil, map[string]any{"state": "closed"}, "scope stale"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.issue("frank")
			h.gh.on("POST "+isPath+"/comments", map[string]any{"id": 55})
			h.gh.on("GET "+isPath+"/timeline", orList(tc.timeline))
			h.gh.on("PATCH "+isPath, map[string]any{"state": "closed"})
			token, _ := h.run("issue-reviewer")
			if tc.comment {
				wantOK(t, "the comment", h.do(token, "POST", isPath+"/comments", map[string]any{"body": "Fixed by #12."}))
			}
			res := h.do(token, "PATCH", isPath, tc.body)
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
	// The comment must be this run's, not an earlier one's.
	h := newHarness(t)
	h.issue("frank")
	h.gh.on("POST "+isPath+"/comments", map[string]any{"id": 55})
	h.gh.on("GET "+isPath+"/timeline", []any{})
	token, _ := h.run("issue-reviewer")
	wantOK(t, "an earlier run's comment", h.do(token, "POST", isPath+"/comments", map[string]any{"body": "Looking."}))
	token, _ = h.run("issue-reviewer")
	wantRefused(t, "a close after it", h.do(token, "PATCH", isPath, map[string]any{"state": "closed", "state_reason": "completed"}), "scope stale")
}

// The reviewer closes my PR only after the fixer's comment proposing it, on this
// head, when nobody ever reopened it.
func TestScopeObsolete(t *testing.T) {
	const proposal = "This PR looks **obsolete**: #2897 deleted the workflow it changes."
	comments := r + "/issues/42/comments"
	before, after := t0.Add(-time.Hour).Format(time.RFC3339), t0.Add(time.Hour).Format(time.RFC3339)
	closed := map[string]any{"state": "closed"}
	for _, tc := range []struct {
		name     string
		author   string
		comment  string // the fixer's newest PR comment; "" for none
		headAt   string // the head commit's date
		timeline []any
		body     map[string]any
		refused  string
	}{
		{"the fixer proposed it", owner, proposal, before, nil, closed, ""},
		{"no proposal", owner, "", before, nil, closed, "scope obsolete"},
		{"the fixer's newest comment is another", owner, "Merged main.", before, nil, closed, "scope obsolete"},
		{"a newer head than the proposal", owner, proposal, after, nil, closed, "scope obsolete"},
		{"reopened since", owner, proposal, before, []any{map[string]any{"event": "reopened", "created_at": after}}, closed, "scope obsolete"},
		{"reopened before the proposal", owner, proposal, before, []any{map[string]any{"event": "reopened", "created_at": before}}, closed, "scope obsolete"},
		{"someone else's PR", "alice", "", before, nil, closed, "scope obsolete"},
		{"a reopen", owner, proposal, before, nil, map[string]any{"state": "open"}, "no action"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.pr(tc.author)
			h.gh.on("POST "+comments, map[string]any{"id": 55})
			h.gh.on("GET "+r+"/commits/"+head, map[string]any{"sha": head, "commit": map[string]any{"committer": map[string]any{"date": tc.headAt}}})
			h.gh.on("GET "+r+"/issues/42/timeline", orList(tc.timeline))
			h.gh.on("PATCH "+prPath, closed)
			if tc.comment != "" {
				token, _ := h.run("pr-fixer")
				wantOK(t, "the fixer's comment", h.do(token, "POST", comments, map[string]any{"body": tc.comment}))
			}
			token, _ := h.run("pr-reviewer")
			res := h.do(token, "PATCH", prPath, tc.body)
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
	h := newHarness(t)
	h.pr(owner)
	token, _ := h.run("pr-fixer")
	wantRefused(t, "the fixer's close", h.do(token, "PATCH", prPath, closed), "not granted")
}

// issue_actions: Jingles reopens only an issue it closed that nobody reopened
// since, and only after this run's comment.
func TestScopeJinglesClosed(t *testing.T) {
	reopenedLater := map[string]any{"event": "reopened", "actor": usr("frank"), "created_at": "2030-01-01T00:00:00Z"}
	reopenedBefore := map[string]any{"event": "reopened", "actor": usr("frank"), "created_at": "2020-01-01T00:00:00Z"}
	for _, tc := range []struct {
		name            string
		closedByJingles bool
		comment         bool
		timeline        []any
		refused         string
	}{
		{"a close of mine, asked to reopen", true, true, []any{reopenedBefore}, ""},
		{"no comment first", true, false, nil, "scope jingles-closed"},
		{"someone else closed it", false, true, nil, "scope jingles-closed"},
		{"people reopened it since", true, true, []any{reopenedLater}, "scope jingles-closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			is := h.issue("frank")
			h.gh.on("POST "+isPath+"/comments", map[string]any{"id": 55})
			h.gh.on("GET "+isPath+"/timeline", orList(tc.timeline))
			h.gh.on("PATCH "+isPath, map[string]any{"state": "open"})
			if tc.closedByJingles {
				token, _ := h.run("issue-reviewer")
				h.gh.on("GET "+isPath+"/timeline", []any{})
				wantOK(t, "the close's comment", h.do(token, "POST", isPath+"/comments", map[string]any{"body": "Fixed by #12."}))
				wantOK(t, "the close", h.do(token, "PATCH", isPath, map[string]any{"state": "closed", "state_reason": "completed"}))
				h.gh.on("GET "+isPath+"/timeline", orList(tc.timeline))
			}
			is.State = "closed"
			token, _ := h.run("issue-reviewer")
			if tc.comment {
				wantOK(t, "the comment", h.do(token, "POST", isPath+"/comments", map[string]any{"body": "Reopened, thanks."}))
			}
			res := h.do(token, "PATCH", isPath, map[string]any{"state": "open"})
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
	// Never an open issue, and never the implementer.
	h := newHarness(t)
	h.issue("frank", owner)
	token, _ := h.run("issue-implementer")
	wantRefused(t, "the implementer reopening", h.do(token, "PATCH", isPath, map[string]any{"state": "open"}), "not granted")
}

func TestScopeUnowned(t *testing.T) {
	linked := map[string]any{"event": "cross-referenced", "source": map[string]any{"type": "issue",
		"issue": map[string]any{"number": 9, "state": "open", "pull_request": map[string]any{"url": "u"}}}}
	closedPR := map[string]any{"event": "cross-referenced", "source": map[string]any{"type": "issue",
		"issue": map[string]any{"number": 9, "state": "closed", "pull_request": map[string]any{"url": "u"}}}}
	mention := map[string]any{"event": "cross-referenced", "source": map[string]any{"type": "issue",
		"issue": map[string]any{"number": 8, "state": "open"}}}
	for _, tc := range []struct {
		name      string
		assignees []any
		timeline  []any
		refused   string
	}{
		{"unowned", nil, []any{closedPR, mention, map[string]any{"event": "labeled"}}, ""},
		{"already mine", []any{usr(owner)}, nil, ""},
		{"someone else's", []any{usr("erin")}, nil, "scope unowned"},
		{"an open PR", nil, []any{linked}, "scope unowned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.issue("frank")
			h.gh.on("GET "+isPath, map[string]any{"state": "open", "assignees": orList(tc.assignees)})
			h.gh.on("GET "+isPath+"/timeline", orList(tc.timeline))
			h.gh.on("POST "+isPath+"/assignees", map[string]any{"assignees": []any{usr(owner)}})
			token, _ := h.run("issue-reviewer")
			res := h.do(token, "POST", isPath+"/assignees", map[string]any{"assignees": []string{owner}})
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
}

// The issue's author, who offered to take it, is assigned like me: only while
// the issue is unowned. Anyone else still needs consent.
func TestScopeAuthor(t *testing.T) {
	for _, tc := range []struct {
		name      string
		assignees []any
		refused   string
	}{
		{"unowned", nil, ""},
		{"mine", []any{usr(owner)}, ""},
		{"someone else's", []any{usr("erin")}, "scope unowned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.issue("frank")
			h.gh.on("GET "+isPath, map[string]any{"state": "open", "assignees": orList(tc.assignees)})
			h.gh.on("GET "+isPath+"/timeline", []any{})
			h.gh.on("POST "+isPath+"/assignees", map[string]any{"assignees": []any{usr("frank")}})
			token, _ := h.run("issue-reviewer")
			res := h.do(token, "POST", isPath+"/assignees", map[string]any{"assignees": []string{"frank"}})
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
}

func TestScopeConsented(t *testing.T) {
	reaction := func(login, content string) map[string]any {
		return map[string]any{"user": usr(login), "content": content}
	}
	reply := func(id int, login, at string) map[string]any {
		return map[string]any{"id": id, "user": usr(login), "body": "Sure!", "created_at": at}
	}
	after, before := "2026-12-04T16:00:00Z", "2026-12-04T14:00:00Z"
	for _, tc := range []struct {
		name      string
		ask       string
		reactions []any
		replies   []any
		refused   string
	}{
		{"a thumbs-up", "Could I assign this to you, @erin?", []any{reaction("erin", "+1")}, nil, ""},
		{"a heart", "Could I assign this to you, @Erin?", []any{reaction("ERIN", "heart")}, nil, ""},
		{"a yes reply", "Could I assign this to you, @erin?", nil, []any{reply(56, "erin", after)}, ""},
		{"someone else's thumbs-up", "Could I assign this to you, @erin?", []any{reaction("gus", "+1")}, nil, "scope consented"},
		{"a thumbs-down", "Could I assign this to you, @erin?", []any{reaction("erin", "-1")}, nil, "scope consented"},
		{"someone else's reply", "Could I assign this to you, @erin?", nil, []any{reply(56, "gus", after)}, "scope consented"},
		{"a reply from before the ask", "Could I assign this to you, @erin?", nil, []any{reply(56, "erin", before)}, "scope consented"},
		{"never asked", "Could I assign this to you, @gus?", []any{reaction("erin", "+1")}, nil, "fetch reactions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.issue("frank")
			h.gh.on("POST "+isPath+"/comments", map[string]any{"id": 55})
			h.gh.on("GET "+r+"/issues/comments/55/reactions", orList(tc.reactions))
			h.gh.on("GET "+isPath+"/comments", append(orList(tc.replies), map[string]any{"id": 55, "user": usr(owner), "body": tc.ask, "created_at": "2026-12-04T15:00:00Z"}))
			h.gh.on("POST "+isPath+"/assignees", map[string]any{"assignees": []any{usr("erin")}})
			token, _ := h.run("issue-reviewer")
			wantOK(t, "the ask", h.do(token, "POST", isPath+"/comments", map[string]any{"body": tc.ask}))
			token, _ = h.run("issue-reviewer")
			res := h.do(token, "POST", isPath+"/assignees", map[string]any{"assignees": []string{"erin"}})
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
}

func TestScopeIssueBranch(t *testing.T) {
	for _, tc := range []struct{ branch, refused string }{
		{"jingles/issue-7", ""},
		{"jingles/issue-70", "scope issue-branch"},
		{"main", "scope issue-branch"},
	} {
		h := newHarness(t)
		h.issue("frank", owner)
		token, _ := h.run("issue-implementer")
		res := h.do(token, http.MethodPost, "/github"+ghcore.PushPath, map[string]any{"commit": head2, "create": true, "branch": tc.branch})
		if tc.refused == "" {
			wantOK(t, tc.branch, res)
		} else {
			wantRefused(t, tc.branch, res, tc.refused)
		}
	}
	// It may not push to an existing PR's branch.
	h := newHarness(t)
	h.issue("frank", owner)
	token, _ := h.run("issue-implementer")
	wantRefused(t, "pr.push", h.do(token, http.MethodPost, "/github"+ghcore.PushPath, map[string]any{"commit": head2}), "not granted")
}

func TestScopeIssueDraft(t *testing.T) {
	good := func() map[string]any {
		return map[string]any{"title": "Fix the crash", "body": "Streams the workload.\n\nFixes #7",
			"head": "jingles/issue-7", "base": "main", "draft": true}
	}
	for _, tc := range []struct {
		name      string
		edit      func(map[string]any)
		assignees []any
		state     string
		refused   string
	}{
		{name: "a draft that fixes the issue"},
		{name: "not a draft", edit: func(b map[string]any) { b["draft"] = false }, refused: "scope issue-draft"},
		{name: "no draft flag", edit: func(b map[string]any) { delete(b, "draft") }, refused: "scope issue-draft"},
		{name: "another branch", edit: func(b map[string]any) { b["head"] = "jingles/issue-8" }, refused: "scope issue-draft"},
		{name: "another base", edit: func(b map[string]any) { b["base"] = "release" }, refused: "scope issue-draft"},
		{name: "fixes another issue", edit: func(b map[string]any) { b["body"] = "Fixes #70" }, refused: "scope issue-draft"},
		{name: "fixes nothing", edit: func(b map[string]any) { b["body"] = "Streams it." }, refused: "scope issue-draft"},
		{name: "another field", edit: func(b map[string]any) { b["maintainer_can_modify"] = true }, refused: "scope issue-draft"},
		{name: "unassigned since", assignees: []any{usr("erin")}, refused: "scope issue-draft"},
		{name: "closed since", state: "closed", refused: "scope issue-draft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.issue("frank", owner)
			assignees := tc.assignees
			if assignees == nil {
				assignees = []any{usr(owner)}
			}
			h.gh.on("GET "+isPath, map[string]any{"state": or(tc.state, "open"), "assignees": assignees})
			h.gh.on("GET "+r, map[string]any{"default_branch": "main"})
			h.gh.on("POST "+r+"/pulls", map[string]any{"id": 77, "html_url": "https://github.com/" + repo + "/pull/77"})
			token, _ := h.run("issue-implementer")
			body := good()
			if tc.edit != nil {
				tc.edit(body)
			}
			res := h.do(token, "POST", r+"/pulls", body)
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
}

// handoff.py: only the implementer's open draft of mine is marked ready, and only
// people other than me and bots are requested on it.
func TestScopeHandOff(t *testing.T) {
	pull := func(edit func(map[string]any)) map[string]any {
		p := map[string]any{"state": "open", "draft": true, "user": usr(owner),
			"body": "Streams it.\n\nFixes #7\n\n<!-- issue-implementer run=3 call=2 -->",
			"head": map[string]any{"ref": "jingles/issue-7", "repo": map[string]any{"full_name": repo}}}
		if edit != nil {
			edit(p)
		}
		return p
	}
	ready := `mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) { pullRequest { isDraft } } }`
	for _, tc := range []struct {
		name    string
		edit    func(map[string]any)
		refused string
	}{
		{name: "the implementer's draft"},
		{name: "not a draft", edit: func(p map[string]any) { p["draft"] = false }, refused: "scope implementer-draft"},
		{name: "not the implementer's", edit: func(p map[string]any) { p["body"] = "Mine." }, refused: "scope implementer-draft"},
		{name: "another branch", edit: func(p map[string]any) { p["head"].(map[string]any)["ref"] = "fix" }, refused: "scope implementer-draft"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			p := h.pr(owner)
			p.HeadRef, p.HeadRepo, p.Draft = "jingles/issue-7", repo, true
			h.gh.node("PR_42", "PullRequest", prNum)
			h.gh.on("GET "+prPath, pull(tc.edit))
			h.gh.onGraphQL("markPullRequestReadyForReview", map[string]any{"markPullRequestReadyForReview": map[string]any{}})
			token, _ := h.run("pr-handoff")
			res := h.gql(token, ready, map[string]any{"id": "PR_42"})
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
	h := newHarness(t)
	p := h.pr(owner)
	p.HeadRef, p.HeadRepo = "jingles/issue-7", repo
	h.gh.on("GET "+prPath, pull(func(p map[string]any) { p["draft"] = false }))
	h.gh.on("POST "+prPath+"/requested_reviewers", map[string]any{"number": prNum})
	token, _ := h.run("pr-handoff")
	wantOK(t, "erin", h.do(token, "POST", prPath+"/requested_reviewers", map[string]any{"reviewers": []string{"erin"}}))
	for name, who := range map[string][]string{"me": {owner}, "a bot": {"dependabot[bot]"}, "two": {"erin", "gus"}} {
		wantRefused(t, name, h.do(token, "POST", prPath+"/requested_reviewers", map[string]any{"reviewers": who}), "scope handoff-reviewer")
	}
	// Someone else's PR is outside the grant.
	h = newHarness(t)
	h.pr("alice")
	token, _ = h.run("pr-handoff")
	wantRefused(t, "alice's PR", h.do(token, "POST", prPath+"/requested_reviewers", map[string]any{"reviewers": []string{"erin"}}), "outside pr-handoff's grant")
}

// branch_cleanup.py: only a merged or closed PR's own head branch is deleted, anyone's PR, while it
// is at the PR's last head, is not the default branch, and no open PR uses it.
func TestScopeBranchCleanup(t *testing.T) {
	const branch = "jingles/issue-4"
	ref := r + "/git/refs/heads/" + branch
	pull := func(edit func(map[string]any)) map[string]any {
		p := map[string]any{"state": "closed", "user": usr(owner),
			"head": map[string]any{"ref": branch, "sha": head, "repo": map[string]any{"full_name": repo}}}
		if edit != nil {
			edit(p)
		}
		return p
	}
	// repos sets agent_settings.branch_cleanup.repos, which the shipped settings
	// set to repos other than this one.
	repos := func(list string) func(string) string {
		return func(s string) string {
			return strings.Replace(s, "agent_settings: { ", "agent_settings: { branch_cleanup: { repos: "+list+" }, ", 1)
		}
	}
	inList := repos("[Inference-Sim/inference-sim]")
	other := func(headRef, base string) map[string]any {
		return map[string]any{"number": 50, "base": map[string]any{"ref": base},
			"head": map[string]any{"ref": headRef, "repo": map[string]any{"full_name": repo}}}
	}
	for _, tc := range []struct {
		name    string
		edit    func(map[string]any)
		tip     string
		open    []any
		path    string
		refused string
	}{
		{name: "my merged PR's branch"},
		{name: "alice's merged PR's branch", edit: func(p map[string]any) { p["user"] = usr("alice") }},
		{name: "another open PR elsewhere", open: []any{other("fix", "main")}},
		{name: "reopened", edit: func(p map[string]any) { p["state"] = "open" }, refused: "scope closed-head"},
		{name: "another branch", path: r + "/git/refs/heads/fix", refused: "scope closed-head"},
		{name: "the default branch", edit: func(p map[string]any) { p["head"].(map[string]any)["ref"] = "main" }, path: r + "/git/refs/heads/main", refused: "scope closed-head"},
		{name: "pushed after the close", tip: head2, refused: "scope closed-head"},
		{name: "the base of an open PR", open: []any{other("fix", branch)}, refused: "scope closed-head"},
		{name: "the head of an open PR", open: []any{other(branch, "main")}, refused: "scope closed-head"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, inList)
			p := h.pr(owner)
			p.State, p.HeadRef, p.HeadRepo = "merged", branch, repo
			path := or(tc.path, ref)
			name := strings.TrimPrefix(path, r+"/git/refs/heads/")
			h.gh.on("GET "+prPath, pull(tc.edit))
			h.gh.on("GET "+r, map[string]any{"default_branch": "main"})
			h.gh.on("GET "+r+"/git/ref/heads/"+name, map[string]any{"object": map[string]any{"sha": or(tc.tip, head)}})
			h.gh.on("GET "+r+"/pulls", orList(tc.open))
			h.gh.rest["DELETE "+path] = jsonResp(204, nil)
			token, _ := h.run("pr-branch-cleanup")
			res := h.do(token, "DELETE", path, nil)
			if tc.refused == "" {
				wantOK(t, tc.name, res)
			} else {
				wantRefused(t, tc.name, res, tc.refused)
			}
		})
	}
	// An open PR, a fork's, and one in a repo outside branch_cleanup.repos are outside the grant.
	for name, tc := range map[string]struct {
		settings func(string) string
		edit     func(*ghclient.PR)
	}{
		"open":            {inList, func(p *ghclient.PR) { p.State = "open" }},
		"a fork's":        {inList, func(p *ghclient.PR) { p.HeadRepo = "alice/inference-sim" }},
		"not in the list": {repos("[inference-sim/accuracy-dashboard]"), func(*ghclient.PR) {}},
	} {
		h := newHarness(t, tc.settings)
		p := h.pr(owner)
		p.State, p.HeadRef, p.HeadRepo = "merged", branch, repo
		tc.edit(p)
		token, _ := h.run("pr-branch-cleanup")
		wantRefused(t, name, h.do(token, "DELETE", ref, nil), "outside pr-branch-cleanup's grant")
	}
	// An empty list lets it into every watched repo.
	h := newHarness(t, repos("[]"))
	p := h.pr(owner)
	p.State, p.HeadRef, p.HeadRepo = "merged", branch, repo
	h.gh.on("GET "+prPath, pull(nil))
	h.gh.on("GET "+r, map[string]any{"default_branch": "main"})
	h.gh.on("GET "+r+"/git/ref/heads/"+branch, map[string]any{"object": map[string]any{"sha": head}})
	h.gh.on("GET "+r+"/pulls", orList(nil))
	h.gh.rest["DELETE "+ref] = jsonResp(204, nil)
	token, _ := h.run("pr-branch-cleanup")
	wantOK(t, "an empty list", h.do(token, "DELETE", ref, nil))
}

// In manual mode only a review goes up on a PR: every other write is refused
// first. Posting modes are about PRs, so the issue agents still act.
func TestManualModeRefusesActs(t *testing.T) {
	manual := func(s string) string {
		return strings.Replace(s, "posting: { default: auto }", "posting: { default: manual }", 1)
	}
	h := newHarness(t, manual)
	h.pr(owner)
	token, _ := h.run("pr-fixer")
	wantRefused(t, "a PR comment in manual mode", h.do(token, "POST", r+"/issues/42/comments", map[string]any{"body": "b"}), "manual posting mode")
	if n := h.gh.writes(); n != 0 {
		t.Errorf("%d writes reached GitHub", n)
	}

	h = newHarness(t, manual)
	h.issue("frank")
	h.gh.on("POST "+isPath+"/comments", map[string]any{"id": 1})
	token, _ = h.run("issue-reviewer")
	wantOK(t, "an issue comment in manual mode", h.do(token, "POST", isPath+"/comments", map[string]any{"body": "b"}))
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func orList(l []any) []any {
	if l == nil {
		return []any{}
	}
	return l
}

// A call while the connection's adapter is down is one to try again later.
func TestAdapterDownIsUnavailable(t *testing.T) {
	h := newHarness(t)
	token, _ := h.run("pr-reviewer")
	h.SetDown("github", true)
	h.Discover() // as the engine's next step does
	if res := h.do(token, http.MethodGet, "/repos/"+repo+"/pulls/42", nil); res.status != http.StatusServiceUnavailable || !strings.Contains(res.refused(), "not available") {
		t.Errorf("while down = %d %s", res.status, res.body)
	}
	// Back up, the call reaches the fake GitHub, which has no such route.
	h.SetDown("github", false)
	h.Discover()
	if res := h.do(token, http.MethodGet, "/repos/"+repo+"/pulls/42", nil); res.status != http.StatusNotFound || res.refused() != "" {
		t.Errorf("once back = %d %s", res.status, res.body)
	}
}
