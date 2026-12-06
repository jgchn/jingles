package ghapitest

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// A request that carries the run's own token anywhere but its Authorization
// header is refused, and neither the refusal nor the audit log repeats it.
func TestRunTokenNeverPassesOn(t *testing.T) {
	h := newHarness(t)
	h.gh.on("POST "+issueComments, 201, map[string]any{"id": 1})
	h.gh.graphql = func(ghcore.GraphQLRequest) (*ghcore.Response, error) {
		return nodeAnswer("IssueComment", repo, 42), nil
	}
	token, run := h.newRun("tester")
	escaped := strings.Replace(token, "t", `t`, 1) // "token-..." with its t JSON-escaped
	calls := []struct {
		name, method, path string
		body               any
		header             string
	}{
		{"in a body", "POST", "/github" + issueComments, map[string]any{"body": "see " + token}, ""},
		{"upper-cased", "POST", "/github" + issueComments, map[string]any{"body": strings.ToUpper(token)}, ""},
		{"JSON-escaped", "POST", "/github" + issueComments, `{"body": "` + escaped + `"}`, ""},
		{"in a query", "GET", "/github/repos/" + repo + "/pulls/42?x=" + token, nil, ""},
		{"in a path", "GET", "/github/repos/" + repo + "/contents/" + token, nil, ""},
		{"in a header", "GET", "/github/repos/" + repo + "/pulls/42", nil, token},
		{"in a GraphQL variable", "POST", "/github/graphql",
			map[string]any{"query": `mutation($id: ID!, $b: String!) { addReaction(input: {subjectId: $id, content: $b}) { clientMutationId } }`,
				"variables": map[string]any{"id": "IC_1", "b": token}}, ""},
	}
	for _, tc := range calls {
		res := h.doWith(token, tc.method, tc.path, tc.body, tc.header)
		if res.status != 403 || strings.Contains(strings.ToLower(string(res.body)), strings.ToLower(token)) {
			t.Errorf("%s: %d %s", tc.name, res.status, res.body)
		}
	}
	if len(h.gh.writes()) != 0 {
		t.Error("a request with the run's token reached GitHub")
	}
	for _, e := range h.audit(run.ID) {
		all := strings.ToLower(e.Path + e.Reason + e.Body + e.Summary)
		if strings.Contains(all, strings.ToLower(token)) || e.Outcome != core.AuditRefused {
			t.Errorf("audit entry %d: %+v", e.Seq, e)
		}
	}
}

// Refusals name what was wrong, not the agent's value, which the audit log keeps
// as the reason.
func TestRefusalsQuoteNoAgentValues(t *testing.T) {
	const secret = "s3cretvalue"
	h := newHarness(t)
	h.gh.graphql = func(ghcore.GraphQLRequest) (*ghcore.Response, error) {
		return jsonResp(200, map[string]any{"errors": []any{map[string]any{"message": "Could not resolve to a node with the global id of '" + secret + "'"}}}), nil
	}
	token, run := h.newRun("tester")
	h.snaps.snap.(*ghclient.PR).RequestedEver = true
	rtoken, rrun := h.newRun("pr-reviewer")
	calls := []struct {
		token, method, path string
		body                any
	}{
		{token, "POST", "/github/graphql", map[string]any{"query": `mutation($id: ID!) { addReaction(input: {subjectId: $id, content: EYES}) { clientMutationId } }`, "variables": map[string]any{"id": secret}}},
		{token, "POST", "/github/graphql", map[string]any{"query": secret + " {"}},
		{token, "POST", "/github/graphql", map[string]any{"query": `{ x }`, secret: 1}},
		{token, "GET", "/github/repos/" + repo + "/pulls/42?a=1&a=" + secret, nil},
		{token, "POST", "/github" + issueComments, "{" + secret},
		{token, "POST", "/github" + ghcore.PushPath, map[string]any{secret: 1}},
		{token, "GET", "/github/repos/o/" + secret + "/pulls/1", nil},
		{rtoken, "POST", "/github/repos/" + repo + "/pulls/42/reviews", map[string]any{"event": "APPROVE", "commit_id": secret}},
	}
	for _, tc := range calls {
		res := h.do(tc.token, tc.method, tc.path, tc.body)
		if res.status/100 != 4 || strings.Contains(res.refused(), secret) {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, res.status, res.body)
		}
	}
	for _, id := range []int64{run.ID, rrun.ID} {
		for _, e := range h.audit(id) {
			if strings.Contains(e.Reason, secret) {
				t.Errorf("audit reason: %s", e.Reason)
			}
		}
	}
}

// doWith is do with an X-Extra header, when header is set.
func (h *ghHarness) doWith(token, method, path string, body any, header string) result {
	h.t.Helper()
	if header == "" {
		return h.do(token, method, path, body)
	}
	req := httptest.NewRequest(method, path, nil)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-Extra", header)
	w := httptest.NewRecorder()
	h.Proxy().ServeHTTP(w, req)
	return result{status: w.Code, body: w.Body.Bytes(), header: w.Header()}
}
