package ghapitest

import (
	"net/url"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/ghconf"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/engine/harness"
)

// pr-reviewer.md's thread query, and assigner.py's DISCUSSION_QUERY.
const (
	threadsQuery = `query($id: ID!) { node(id: $id) { ... on PullRequest { reviewThreads(first: 100) { nodes { id isResolved comments(first: 100) { nodes { databaseId author { login } body pullRequestReview { body } } } } } } } }`
	discussion   = `query($owner: String!, $name: String!, $number: Int!) {
  repository(owner: $owner, name: $name) {
    issueOrPullRequest(number: $number) {
      __typename
      ... on Issue { author { login } assignees(first: 100) { nodes { login } } participants(first: 100) { nodes { login } } }
      ... on PullRequest { author { login } assignees(first: 100) { nodes { login } } participants(first: 100) { nodes { login } } }
    }
  }
}`
)

// forwardedGraphQL records the GraphQL calls that reached GitHub, past node
// lookups, which resolve to typ.
func forwardedGraphQL(h *ghHarness, typ string) *[]ghcore.GraphQLRequest {
	var sent []ghcore.GraphQLRequest
	h.gh.graphql = func(req ghcore.GraphQLRequest) (*ghcore.Response, error) {
		if req.Query == ghapi.NodeQuery {
			return nodeAnswer(typ, repo, 42), nil
		}
		sent = append(sent, req)
		return jsonResp(200, map[string]any{"data": map[string]any{}}), nil
	}
	return &sent
}

// A GraphQL read reaches only the node it is bound to: a field that leaves it
// (another PR by number, the repo, an owner's other repos, a blob) is refused
// before anything is sent with the read token.
func TestGraphQLReadsStayOnTheirNode(t *testing.T) {
	escapes := map[string]string{
		"another PR by number": `query($id: ID!) { node(id: $id) { ... on PullRequest { repository { pullRequest(number: 99) { body } } } } }`,
		"another private repo": `query($id: ID!) { node(id: $id) { ... on PullRequest { repository { owner { repository(name: "other-private") { object(expression: "HEAD:x") { ... on Blob { text } } } } } } } }`,
		"an author's repos":    `query($id: ID!) { node(id: $id) { ... on PullRequest { author { ... on User { repositories(first: 5) { nodes { name } } } } } } }`,
		"cross-references":     `query($id: ID!) { node(id: $id) { ... on PullRequest { timelineItems(first: 5) { nodes { ... on CrossReferencedEvent { source { ... on Issue { body } } } } } } } }`,
		"a nested node by id":  `query($id: ID!) { node(id: $id) { ... on PullRequest { reviewThreads(first: 1) { edges { node(id: "R_other") { id } } } } } }`,
		"a search below root":  `query($id: ID!) { node(id: $id) { ... on PullRequest { search(query: "x", type: ISSUE, first: 1) { nodes { __typename } } } } }`,
		"a root argument":      `query($id: ID!) { node(id: $id, extra: 1) { id } }`,
	}
	for name, q := range escapes {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			sent := forwardedGraphQL(h, "PullRequest")
			token, _ := h.newRun("reader")
			res := h.gql(token, q, map[string]any{"id": "PR_42"})
			if res.status != 403 || len(*sent) != 0 {
				t.Fatalf("got %d %s, %d sent", res.status, res.body, len(*sent))
			}
		})
	}

	h := newHarness(t)
	sent := forwardedGraphQL(h, "PullRequest")
	token, _ := h.newRun("reader")
	if res := h.gql(token, threadsQuery, map[string]any{"id": "PR_42"}); res.status != 200 || len(*sent) != 1 {
		t.Fatalf("the reviewer's thread query: %d %s", res.status, res.body)
	}
	if (*sent)[0].Token != ghcore.TokenRead {
		t.Errorf("read with %s", (*sent)[0].Token)
	}
}

// discussion.read reaches any watched repo, bound in code, and no further.
func TestDiscussionReadIsBoundToWatchedRepos(t *testing.T) {
	vars := func(r string) map[string]any {
		owner, name, _ := strings.Cut(r, "/")
		return map[string]any{"owner": owner, "name": name, "number": 7}
	}
	h := newHarness(t)
	sent := forwardedGraphQL(h, "PullRequest")
	token, _ := h.newRun("reader")
	for _, r := range []string{repo, "inference-sim/accuracy-dashboard"} {
		if res := h.gql(token, discussion, vars(r)); res.status != 200 {
			t.Errorf("%s: %d %s", r, res.status, res.body)
		}
	}
	// Without its when:, the code still binds it to the watched repos.
	h.Raw().Connections["github"].Actions["discussion.read"] = raw(t, "graphql: [{ query: repository }]")
	n := len(*sent)
	if res := h.gql(token, discussion, vars("someone/private")); res.status != 403 || len(*sent) != n {
		t.Errorf("an unwatched repo: %d %s", res.status, res.body)
	}
	blob := `query { repository(owner: "inference-sim", name: "inference-sim") { object(expression: "HEAD:x") { ... on Blob { text } } } }`
	if res := h.gql(token, blob, nil); res.status != 403 || len(*sent) != n {
		t.Errorf("a blob: %d %s", res.status, res.body)
	}
	other := `query { repository(owner: "inference-sim", name: "inference-sim") { issueOrPullRequest(number: 7) { ... on PullRequest { headRepository { name } } } } }`
	if res := h.gql(token, other, nil); res.status != 403 || len(*sent) != n {
		t.Errorf("a repository below the number: %d %s", res.status, res.body)
	}
}

// A mutation's result is a fixed selection, never the agent's, which would be
// read with the write token.
func TestMutationResultIsFixed(t *testing.T) {
	h := newHarness(t)
	sent := forwardedGraphQL(h, "PullRequestReviewThread")
	token, _ := h.newRun("tester")
	q := `mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { pullRequest { repository { owner { repository(name: "other-private") { object(expression: "HEAD:x") { ... on Blob { text } } } } } } } } }`
	if res := h.gql(token, q, map[string]any{"id": "T_1"}); res.status != 200 || len(*sent) != 1 {
		t.Fatalf("got %d %s", res.status, res.body)
	}
	if got := (*sent)[0].Query; strings.Contains(got, "repository") || !strings.Contains(got, "thread {") {
		t.Errorf("forwarded %s", got)
	}
}

// A read that names no repo needs a grant entry with target: repo, and a search
// names the run's repo, or for a public action a repo outside the watched ones.
func TestReadsWithoutARepo(t *testing.T) {
	h := newHarness(t)
	h.gh.on("GET /user/teams", 200, []any{})
	token, _ := h.newRun("reader")
	if res := h.do(token, "GET", "/github/user/teams", nil); res.status != 403 || !strings.Contains(res.refused(), "target: repo") {
		t.Errorf("no target: repo: %d %s", res.status, res.body)
	}
	h.Raw().Grant("reader", "github").ReadEntry("user.teams.read").Target = ghconf.TargetRepo
	if res := h.do(token, "GET", "/github/user/teams", nil); res.status != 200 {
		t.Errorf("target: repo: %d %s", res.status, res.body)
	}

	search := func(q string) result {
		return h.do(token, "GET", "/github/search/issues?"+url.Values{"q": {q}}.Encode(), nil)
	}
	ours := "repo:" + repo + " is:pr reviewed-by:jgchn"
	h.gh.on("GET /search/issues?"+url.Values{"q": {ours}}.Encode(), 200, map[string]any{"items": []any{}})
	if res := search(ours); res.status != 200 {
		t.Errorf("the run's repo: %d %s", res.status, res.body)
	}
	for _, q := range []string{
		"crash",
		"repo:someone/private crash",
		"repo:" + repo + " repo:someone/private",
		"repo:" + repo + " org:someone",
		"repo:" + repo + " user:someone",
		"REPO:someone/private",
		"repo:inference-sim/accuracy-dashboard", // watched, but not the run's
		"-repo:" + repo + " crash",
		"NOT repo:" + repo,
		"repo:" + repo + " -repo:someone/private",
	} {
		if res := search(q); res.status != 403 {
			t.Errorf("%q: %d %s", q, res.status, res.body)
		}
	}

	// A public search names one repo outside the watched ones. config.yaml refuses
	// a public read whose path names no repo, so the code is the second check.
	h.vocab = func(v *ghconf.Vocabulary) {
		v.Actions["public.search"] = &ghconf.Action{Token: ghconf.TokenPublic, REST: []ghconf.RESTRoute{{Method: "GET", Path: "/search/code"}}}
	}
	g := h.Raw().Grant("reader", "github")
	g.Read = append(g.Read, harness.GrantEntry{Action: "public.search"})
	pub := "repo:vllm-project/vllm sampler"
	h.gh.on("GET /search/code?"+url.Values{"q": {pub}}.Encode(), 200, map[string]any{"items": []any{}})
	if res := h.do(token, "GET", "/github/search/code?"+url.Values{"q": {pub}}.Encode(), nil); res.status != 200 {
		t.Errorf("public search: %d %s", res.status, res.body)
	}
	for _, q := range []string{"repo:" + repo + " x", "sampler", "repo:vllm-project/vllm org:x"} {
		if res := h.do(token, "GET", "/github/search/code?"+url.Values{"q": {q}}.Encode(), nil); res.status != 403 {
			t.Errorf("public %q: %d %s", q, res.status, res.body)
		}
	}
}

// A write takes no query string: GitHub would read parameters there that no
// predicate or scope saw.
func TestWritesTakeNoQuery(t *testing.T) {
	h := newHarness(t)
	h.gh.on("POST "+issueComments, 201, map[string]any{"id": 1})
	h.gh.on("POST "+issueComments+"?body=x", 201, map[string]any{"id": 2})
	token, _ := h.newRun("tester")
	if res := h.do(token, "POST", "/github"+issueComments+"?body=x", map[string]any{"body": "hi"}); res.status != 403 {
		t.Errorf("got %d %s", res.status, res.body)
	}
	if n := len(h.gh.writes()); n != 0 {
		t.Errorf("%d writes", n)
	}
}
