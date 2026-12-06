package ghapitest

import (
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// The classification table: each request against a grant, and the action it is
// or why it is refused.
func TestClassification(t *testing.T) {
	reviews := "/github/repos/" + repo + "/pulls/42/reviews"
	tests := []struct {
		name   string
		agent  string
		issue  bool // the run is on issue #42 instead of PR #42
		method string
		path   string
		body   any
		action string // the action it classifies as, if allowed
		refuse string // part of the refusal, if refused
	}{
		{name: "review comment", agent: "reviewer-lite", method: "POST", path: reviews,
			body: map[string]any{"event": "COMMENT", "body": "ok"}, action: "pr.review"},
		{name: "review with no event", agent: "reviewer-lite", method: "POST", path: reviews,
			body: map[string]any{"body": "ok"}, action: "pr.review"},
		{name: "APPROVE needs pr.approve", agent: "reviewer-lite", method: "POST", path: reviews,
			body: map[string]any{"event": "APPROVE", "commit_id": head}, refuse: "pr.approve is not granted"},
		{name: "REQUEST_CHANGES is no action", agent: "reviewer-lite", method: "POST", path: reviews,
			body: map[string]any{"event": "REQUEST_CHANGES"}, refuse: "no action"},
		{name: "submitting a pending review as an approval", agent: "reviewer-lite", method: "POST", path: reviews + "/7/events",
			body: map[string]any{"event": "APPROVE"}, refuse: "no action"},
		{name: "close", agent: "tester", method: "PATCH", path: "/github/repos/" + repo + "/issues/42",
			body: map[string]any{"state": "closed"}, action: "issue.close"},
		{name: "state and title at once", agent: "tester", method: "PATCH", path: "/github/repos/" + repo + "/issues/42",
			body: map[string]any{"state": "closed", "title": "x"}, refuse: "ambiguous"},
		{name: "issue comment endpoint on a PR", agent: "tester", method: "POST", path: "/github/repos/" + repo + "/issues/42/comments",
			body: map[string]any{"body": "hi"}, action: "pr.comment"},
		{name: "issue comment endpoint on an issue", agent: "tester", issue: true, method: "POST", path: "/github/repos/" + repo + "/issues/42/comments",
			body: map[string]any{"body": "hi"}, action: "issue.comment"},
		{name: "unknown path", agent: "tester", method: "POST", path: "/github/repos/" + repo + "/merges",
			body: map[string]any{}, refuse: "no action"},
		{name: "unknown method", agent: "tester", method: "DELETE", path: "/github/repos/" + repo + "/issues/42",
			refuse: "no action"},
		{name: "another repo", agent: "tester", method: "POST", path: "/github/repos/o/other/issues/42/comments",
			body: map[string]any{"body": "hi"}, refuse: "not this run's repo"},
		{name: "another PR", agent: "tester", method: "POST", path: "/github/repos/" + repo + "/issues/43/comments",
			body: map[string]any{"body": "hi"}, refuse: "not this run's subject"},
		{name: "dot segments", agent: "tester", method: "GET", path: "/github/repos/" + repo + "/pulls/42/../43",
			refuse: "segment"},
		{name: "a read not granted", agent: "reviewer-lite", method: "GET", path: "/github/repos/" + repo + "/pulls/42",
			refuse: "pr.read is not granted"},
		{name: "a read", agent: "tester", method: "GET", path: "/github/repos/" + repo + "/pulls/42", action: "pr.read"},
		{name: "a read of another PR", agent: "tester", method: "GET", path: "/github/repos/" + repo + "/pulls/43", refuse: "not this run's subject"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			if tt.issue {
				h.issue(42, "someone")
			}
			h.gh.on("POST /repos/"+repo+"/issues/42/comments", 201, map[string]any{"id": 1})
			h.gh.on("PATCH /repos/"+repo+"/issues/42", 200, map[string]any{"id": 1})
			h.gh.on("GET /repos/"+repo+"/pulls/42", 200, map[string]any{"number": 42})
			h.gh.on("GET /repos/"+repo+"/issues/43", 200, map[string]any{"number": 43, "pull_request": map[string]any{}, "user": map[string]any{"login": "x"}})
			token, run := h.newRun(tt.agent)
			res := h.do(token, tt.method, tt.path, tt.body)
			last := h.last(run.ID)
			if tt.refuse != "" {
				if res.status != 403 || !strings.Contains(res.refused(), tt.refuse) {
					t.Fatalf("got %d %s; want 403 with %q", res.status, res.body, tt.refuse)
				}
				if last.Outcome != core.AuditRefused || last.Reason != res.refused() {
					t.Errorf("audit = %+v", last)
				}
				return
			}
			if res.status/100 != 2 || last.Action != tt.action || last.Outcome != core.AuditOK {
				t.Errorf("got %d %s, audit %+v; want %s", res.status, res.body, last, tt.action)
			}
		})
	}
}

func TestGraphQLClassification(t *testing.T) {
	const react = `mutation($id: ID!) { addReaction(input: {subjectId: $id, content: EYES}) { clientMutationId } }`
	tests := []struct {
		name   string
		agent  string
		query  string
		node   *ghcore.Response // the node query's answer
		action string
		refuse string
	}{
		{name: "reaction on this PR's comment", agent: "tester", query: react,
			node: nodeAnswer("IssueComment", repo, 42), action: "reaction.add"},
		{name: "reaction on a review comment", agent: "tester", query: react,
			node: nodeAnswer("PullRequestReviewComment", repo, 42), action: "reaction.add"},
		{name: "reaction on another PR's comment", agent: "tester", query: react,
			node: nodeAnswer("IssueComment", repo, 7), refuse: "not this run's subject"},
		{name: "reaction in another repo", agent: "tester", query: react,
			node: nodeAnswer("IssueComment", "o/other", 42), refuse: "not this run's repo"},
		{name: "reaction on a node type no route takes", agent: "tester", query: react,
			node: nodeAnswer("PullRequestReview", repo, 42), refuse: "no action"},
		{name: "submit as approval is no action", agent: "reviewer-lite",
			query: `mutation { submitPullRequestReview(input: {pullRequestReviewId: "PRR_1", event: APPROVE}) { clientMutationId } }`,
			node:  nodeAnswer("PullRequestReview", repo, 42), refuse: "no action"},
		{name: "submit as a comment is no action", agent: "reviewer-lite",
			query: `mutation { submitPullRequestReview(input: {pullRequestReviewId: "PRR_1", event: COMMENT}) { clientMutationId } }`,
			node:  nodeAnswer("PullRequestReview", repo, 42), refuse: "no action"},
		{name: "two operations", agent: "tester", query: react + " query { viewer { login } }", refuse: "exactly one operation"},
		{name: "alias", agent: "tester", query: `mutation { r: addReaction(input: {subjectId: "IC_1", content: EYES}) { clientMutationId } }`, refuse: "aliases"},
		{name: "unknown mutation", agent: "tester", query: `mutation { mergePullRequest(input: {pullRequestId: "PR_42"}) { clientMutationId } }`, refuse: "no action"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			var forwarded []ghcore.GraphQLRequest
			h.gh.graphql = func(req ghcore.GraphQLRequest) (*ghcore.Response, error) {
				if req.Query == ghapi.NodeQuery {
					return tt.node, nil
				}
				forwarded = append(forwarded, req)
				return jsonResp(200, map[string]any{"data": map[string]any{"addReaction": map[string]any{}}}), nil
			}
			token, run := h.newRun(tt.agent)
			res := h.gql(token, tt.query, map[string]any{"id": "IC_1"})
			last := h.last(run.ID)
			if tt.refuse != "" {
				if res.status != 403 || !strings.Contains(res.refused(), tt.refuse) || len(forwarded) != 0 {
					t.Fatalf("got %d %s, forwarded %d; want 403 with %q", res.status, res.body, len(forwarded), tt.refuse)
				}
				return
			}
			if res.status != 200 || last.Action != tt.action || len(forwarded) != 1 {
				t.Fatalf("got %d %s, audit %+v", res.status, res.body, last)
			}
			// The literal EYES and the variable reach GitHub as one input variable.
			in := forwarded[0].Variables["input"].(map[string]any)
			if in["subjectId"] != "IC_1" || in["content"] != "EYES" || forwarded[0].Token != ghcore.TokenWrite {
				t.Errorf("forwarded %+v", forwarded[0])
			}
		})
	}
}
