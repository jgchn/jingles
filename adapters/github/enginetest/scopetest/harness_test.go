package scopetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/enginetest/shipped"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/engine/harness"
)

const (
	owner = "jgchn"
	repo  = "inference-sim/inference-sim"
	head  = "0123456789abcdef0123456789abcdef01234567"
	head2 = "89abcdef0123456789abcdef0123456789abcdef"
	prNum = 42
	isNum = 7
)

var t0 = harness.T0

// cluster is the least of config.yaml besides the shipped grants files.
const cluster = `
owner: jgchn
connections:
  github:
    adapter: github
    scope: [inference-sim/inference-sim]
    settings: { posting: { default: auto }, review: { approve: true, ignore_checks: [codecov/patch] } }
llm: { base_url: "http://litellm" }
images: { agent: agent-img, sandbox: sandbox-img }
agent_settings: { issues: { repos: { inference-sim/inference-sim: { skip_labels: [wontfix] } } } }
`

// shippedConfig is cluster between the shipped agent settings and grants, as
// deploy assembles config.yaml; edit may change the cluster part first.
func shippedConfig(t *testing.T, edit ...func(string) string) *harness.Config {
	t.Helper()
	cfg, err := harness.ParseConfig(t, shippedYAML(t, edit...), ghadapter.Info(nil))
	if err != nil {
		t.Fatalf("the shipped config does not load: %v", err)
	}
	return cfg
}

func shippedYAML(t *testing.T, edit ...func(string) string) []byte {
	t.Helper()
	text := cluster
	for _, e := range edit {
		text = e(text)
	}
	return shipped.Config(t, text)
}

func jsonResp(status int, v any) *ghcore.Response {
	b, _ := json.Marshal(v)
	return &ghcore.Response{Status: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: b}
}

// fakeGitHub answers REST calls by "METHOD /path" (the query is ignored) and
// GraphQL calls by the first registered substring of the query.
type fakeGitHub struct {
	mu      sync.Mutex
	rest    map[string]*ghcore.Response
	graphql [][2]any // substring, response
	nodes   map[string]*ghcore.Response
	calls   []any
}

func (f *fakeGitHub) on(key string, v any) { f.rest[key] = jsonResp(200, v) }

func (f *fakeGitHub) onGraphQL(substr string, data any) {
	f.graphql = append(f.graphql, [2]any{substr, jsonResp(200, map[string]any{"data": data})})
}

func (f *fakeGitHub) REST(_ context.Context, req ghcore.RESTRequest) (*ghcore.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	path, _, _ := strings.Cut(req.Path, "?")
	if r := f.rest[req.Method+" "+path]; r != nil {
		return r, nil
	}
	return jsonResp(404, map[string]any{"message": "Not Found"}), nil
}

func (f *fakeGitHub) GraphQL(_ context.Context, req ghcore.GraphQLRequest) (*ghcore.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	// The proxy's node resolution is the only query asking for __typename.
	if id, _ := req.Variables["id"].(string); strings.Contains(req.Query, "__typename") && f.nodes[id] != nil {
		return f.nodes[id], nil
	}
	for _, g := range f.graphql {
		if strings.Contains(req.Query, g[0].(string)) {
			return g[1].(*ghcore.Response), nil
		}
	}
	return jsonResp(200, map[string]any{"errors": []any{map[string]any{"message": "no fake for " + req.Query}}}), nil
}

// writes are the calls made with the write token.
func (f *fakeGitHub) writes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		switch c := c.(type) {
		case ghcore.RESTRequest:
			if c.Token == ghcore.TokenWrite {
				n++
			}
		case ghcore.GraphQLRequest:
			if c.Token == ghcore.TokenWrite {
				n++
			}
		}
	}
	return n
}

// node answers the proxy's node-id resolution for an id of typ on #number.
func (f *fakeGitHub) node(id, typ string, number int) {
	parent := map[string]any{"number": number, "repository": map[string]any{"nameWithOwner": repo}}
	n := map[string]any{"__typename": typ}
	switch typ {
	case "PullRequest", "Issue":
		n["number"], n["repository"] = number, parent["repository"]
	default:
		n["pullRequest"] = parent
	}
	f.nodes[id] = jsonResp(200, map[string]any{"data": map[string]any{"node": n}})
}

type fakeSnapshots struct {
	snap core.Snapshot
	ci   ghclient.CI
}

func (f *fakeSnapshots) Subject(context.Context, core.SubjectKind, core.SubjectKey) (core.Snapshot, error) {
	return f.snap, nil
}

func (f *fakeSnapshots) CI(context.Context, core.SubjectKey, []string) (ghclient.CI, error) {
	return f.ci, nil
}

type fakeReviews struct{ got []ghapi.Delivery }

func (f *fakeReviews) Deliver(_ context.Context, d ghapi.Delivery) (*ghcore.Response, error) {
	f.got = append(f.got, d)
	return jsonResp(200, map[string]any{"id": 900, "html_url": "https://github.com/" + repo + "/pull/42#review-900"}), nil
}

type fakePusher struct{ got []ghcore.PushRequest }

func (f *fakePusher) Push(_ context.Context, _ *core.Run, req ghcore.PushRequest) (*ghcore.PushResult, error) {
	f.got = append(f.got, req)
	return &ghcore.PushResult{Pushed: req.Commit, Branch: req.Branch}, nil
}

type ghHarness struct {
	*harness.Harness
	t       *testing.T
	gh      *fakeGitHub
	snaps   *fakeSnapshots
	reviews *fakeReviews
	pusher  *fakePusher
}

// newHarness runs the shipped GitHub agent files and grants (edit may change
// the cluster part first), with the github connection's adapter as its pod
// would run it, its API over the test's fakes.
func newHarness(t *testing.T, edit ...func(string) string) *ghHarness {
	t.Helper()
	shippedConfig(t, edit...) // fails the test if what ships does not load
	h := &ghHarness{
		t:       t,
		gh:      &fakeGitHub{rest: map[string]*ghcore.Response{}, nodes: map[string]*ghcore.Response{}},
		snaps:   &fakeSnapshots{ci: ghclient.CI{State: ghclient.CISuccess}},
		reviews: &fakeReviews{}, pusher: &fakePusher{},
	}
	h.pr("alice")
	deps := ghapi.Deps{
		GitHub: h.gh, Snapshots: h.snaps, Reviews: h.reviews, Pusher: h.pusher, Clock: core.NewFakeClock(t0),
		HTTP: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("no network in tests")
		})},
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	h.Harness = harness.New(t, harness.Options{
		Infos: []adapter.Info{ghadapter.Info(nil)}, ConfigYAML: string(shippedYAML(t, edit...)),
		Files: shipped.AgentFiles(t),
		Open: func(_ context.Context, _ string, c adapter.Connection) (any, error) {
			return ghapi.New(c, deps)
		},
	})
	return h
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// pr makes the subject PR #42 by author at head.
func (h *ghHarness) pr(author string) *ghclient.PR {
	p := &ghclient.PR{Origin: "github", Repo: repo, Number: prNum, NodeID: "PR_42", AuthorLogin: author, HeadSHA: head, State: "open", Mergeable: "MERGEABLE", RequestedEver: author != owner}
	h.snaps.snap = p
	return p
}

// issue makes the subject issue #7 by author.
func (h *ghHarness) issue(author string, assignees ...string) *ghclient.Issue {
	is := &ghclient.Issue{Origin: "github", Repo: repo, Number: isNum, NodeID: "I_7", AuthorLogin: author, State: "open", Assignees: assignees}
	h.snaps.snap = is
	return is
}

// run starts a running run of agent on the current subject and returns its token.
func (h *ghHarness) run(agent string) (string, *core.Run) {
	h.t.Helper()
	s := h.snaps.snap
	r := &core.Run{Agent: agent, Subject: s.Key(), Trigger: "test", Version: s.Version()}
	return h.NewRun(r), r
}

type result struct {
	status int
	body   []byte
}

func (r result) refused() string {
	var ref core.Refusal
	_ = json.Unmarshal(r.body, &ref)
	return ref.Refused
}

// do sends one request to the proxy; path is GitHub's, without /github.
func (h *ghHarness) do(token, method, path string, body any) result {
	h.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	url := "/github" + path
	if path == "/github/graphql" || path == "/github"+ghcore.PushPath {
		url = path
	}
	req := httptest.NewRequest(method, url, rd)
	req.Header.Set(core.RunTokenHeader, "Bearer "+token)
	w := httptest.NewRecorder()
	h.Proxy().ServeHTTP(w, req)
	return result{status: w.Code, body: w.Body.Bytes()}
}

func (h *ghHarness) gql(token, query string, vars map[string]any) result {
	h.t.Helper()
	return h.do(token, http.MethodPost, "/github/graphql", map[string]any{"query": query, "variables": vars})
}

// last is the run's newest audit entry.
func (h *ghHarness) last(r *core.Run) *core.AuditEntry {
	h.t.Helper()
	es, err := h.Store().RunAudit(h.Ctx, r.ID)
	if err != nil || len(es) == 0 {
		h.t.Fatalf("no audit entries: %v", err)
	}
	return es[len(es)-1]
}

// marked is a body as api-proxy leaves it: ending with the agent's marker.
func marked(body, agent string) string {
	return body + "\n\n<!-- " + agent + " run=1 call=1 -->"
}

func usr(login string) map[string]any { return map[string]any{"login": login, "type": "User"} }

// wantOK and wantRefused check one call's outcome.
func wantOK(t *testing.T, what string, res result) {
	t.Helper()
	if res.status/100 != 2 {
		t.Errorf("%s: status %d, %s; want it allowed", what, res.status, res.body)
	}
}

func wantRefused(t *testing.T, what string, res result, reason string) {
	t.Helper()
	if res.status != http.StatusForbidden && res.status != http.StatusConflict {
		t.Errorf("%s: status %d, %s; want a refusal", what, res.status, res.body)
		return
	}
	if !strings.Contains(res.refused(), reason) {
		t.Errorf("%s: refused %q; want it to say %q", what, res.refused(), reason)
	}
}
