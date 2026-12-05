package proxy

import (
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/internal/core"
)

func TestMatchTemplate(t *testing.T) {
	tests := []struct {
		tmpl, path string
		want       map[string]string
	}{
		{"/repos/{repo}/pulls/{number}", "/repos/o/r/pulls/5", map[string]string{"repo": "o/r", "number": "5"}},
		{"/repos/{repo}/pulls/{number}", "/repos/o/r/pulls/05", nil},
		{"/repos/{repo}/pulls/{number}", "/repos/o/r/pulls/x", nil},
		{"/repos/{repo}/pulls/{number}", "/repos/o/r/pulls/5/files", nil},
		{"/repos/{repo}/contents/{path}", "/repos/o/r/contents/a/b.go", map[string]string{"repo": "o/r", "path": "a/b.go"}},
		{"/repos/{repo}/commits/{ref}/check-runs", "/repos/o/r/commits/abc/check-runs", map[string]string{"repo": "o/r", "ref": "abc"}},
		{"/repos/{repo}/issues/comments/{id}/reactions", "/repos/o/r/issues/comments/9/reactions", map[string]string{"repo": "o/r", "id": "9"}},
		{"/repos/{repo}", "/repos/o", nil},
	}
	for _, tt := range tests {
		segs, err := splitPath(tt.path)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := matchTemplate(tt.tmpl, segs)
		if ok != (tt.want != nil) || (ok && !equalMaps(got, tt.want)) {
			t.Errorf("matchTemplate(%q, %q) = %v, %v; want %v", tt.tmpl, tt.path, got, ok, tt.want)
		}
	}
	for _, bad := range []string{"/repos/o/r/../x", "/repos/o/r//pulls", "/repos/o/r/pulls/5%2f", "repos/o"} {
		if _, err := splitPath(bad); err == nil {
			t.Errorf("splitPath(%q) accepted", bad)
		}
	}
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestParseGraphQL(t *testing.T) {
	tests := []struct {
		name, query string
		vars        map[string]any
		err         string
		body        map[string]any
	}{
		{name: "inline literals", query: `mutation { addReaction(input: {subjectId: "IC_1", content: EYES}) { clientMutationId } }`,
			body: map[string]any{"subjectId": "IC_1", "content": "EYES"}},
		{name: "one input variable", query: `mutation($in: AddReactionInput!) { addReaction(input: $in) { clientMutationId } }`,
			vars: map[string]any{"in": map[string]any{"subjectId": "IC_1", "content": "EYES"}},
			body: map[string]any{"subjectId": "IC_1", "content": "EYES"}},
		{name: "variables inside the input", query: `mutation($id: ID!, $c: ReactionContent = EYES) { addReaction(input: {subjectId: $id, content: $c}) { clientMutationId } }`,
			vars: map[string]any{"id": "IC_1"},
			body: map[string]any{"subjectId": "IC_1", "content": "EYES"}},
		{name: "query", query: `query($id: ID!) { node(id: $id) { ... on PullRequest { title } } }`,
			vars: map[string]any{"id": "PR_1"}, body: map[string]any{"id": "PR_1"}},
		{name: "two operations", query: `query A { viewer { login } } query B { viewer { login } }`, err: "exactly one operation"},
		{name: "two fields", query: `mutation { a: addReaction(input: {}) { clientMutationId } removeReaction(input: {}) { clientMutationId } }`, err: "exactly one top-level field"},
		{name: "top alias", query: `mutation { x: addReaction(input: {subjectId: "1"}) { clientMutationId } }`, err: "aliases"},
		{name: "nested alias", query: `query { viewer { name: login } }`, err: "aliases"},
		{name: "fragment", query: `query { ...F } fragment F on Query { viewer { login } }`, err: "fragments"},
		{name: "top inline fragment", query: `query { ... on Query { viewer { login } } }`, err: "hide fields"},
		{name: "subscription", query: `subscription { x }`, err: "not allowed"},
		{name: "no input", query: `mutation { addReaction(subjectId: "1") { clientMutationId } }`, err: "input"},
		{name: "a read of another root", query: `query { viewer { login } }`, err: "starts at node or repository"},
		{name: "a read leaving its node", query: `query($id: ID!) { node(id: $id) { ... on PullRequest { repository { name } } } }`, err: "repository is not allowed"},
		{name: "garbage", query: `mutation {`, err: "does not parse"},
	}
	for _, tt := range tests {
		g, err := parseGraphQL(tt.query, tt.vars)
		if tt.err != "" {
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("%s: err = %v, want %q", tt.name, err, tt.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if canonical(g.body) != canonical(tt.body) {
			t.Errorf("%s: body = %v, want %v", tt.name, g.body, tt.body)
		}
	}
	g, err := parseGraphQL(`mutation { addReaction(input: {subjectId: "IC_1", content: EYES}) { clientMutationId } }`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if doc := g.mutationDocument(); !strings.Contains(doc, "mutation ($input: AddReactionInput!)") ||
		!strings.Contains(doc, "addReaction(input: $input)") || !strings.Contains(doc, "reaction {") {
		t.Errorf("rewritten mutation = %s", doc)
	}
	// Every fixed result parses; mutationDocument panics on one that does not.
	for name := range mutationResults {
		g.field.Name = name
		_ = g.mutationDocument()
	}
}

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
			body: map[string]any{"event": "APPROVE"}, refuse: "pr.approve is not granted"},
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
		node   *core.Response // the node query's answer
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
		{name: "submit as approval needs pr.approve", agent: "reviewer-lite",
			query: `mutation { submitPullRequestReview(input: {pullRequestReviewId: "PRR_1", event: APPROVE}) { clientMutationId } }`,
			node:  nodeAnswer("PullRequestReview", repo, 42), refuse: "pr.approve is not granted"},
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
			var forwarded []core.GraphQLRequest
			h.gh.graphql = func(req core.GraphQLRequest) (*core.Response, error) {
				if req.Query == nodeQuery {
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
			if in["subjectId"] != "IC_1" || in["content"] != "EYES" || forwarded[0].Token != core.TokenWrite {
				t.Errorf("forwarded %+v", forwarded[0])
			}
		})
	}
}
