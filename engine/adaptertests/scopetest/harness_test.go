package scopetest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/engine/adaptertests/all"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/host"
	"github.com/jgchn/jingles/engine/internal/proxy"
	"github.com/jgchn/jingles/engine/internal/store"
)

const (
	owner = "jgchn"
	repo  = "inference-sim/inference-sim"
	head  = "0123456789abcdef0123456789abcdef01234567"
	head2 = "89abcdef0123456789abcdef0123456789abcdef"
	prNum = 42
	isNum = 7
)

var (
	agentsDir = filepath.Join("..", "..", "..", "config", "agents")
	t0        = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
)

// cluster is the least of config.yaml besides the shipped grants files.
const cluster = `
owner: jgchn
connections:
  github:
    adapter: github
    repos: [inference-sim/inference-sim]
    settings: { posting: { default: auto }, review: { approve: true, ignore_checks: [codecov/patch] } }
llm: { base_url: "http://litellm" }
images: { agent: agent-img, sandbox: sandbox-img }
issues: { repos: { inference-sim/inference-sim: { skip_labels: [wontfix] } } }
`

// shippedConfig is cluster merged with every config/agents/grants/*.yaml, as
// deploy assembles config.yaml; edit may change the cluster part first.
func shippedConfig(t *testing.T, edit ...func(string) string) *config.Config {
	t.Helper()
	text := cluster
	for _, e := range edit {
		text = e(text)
	}
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(text), &root); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(agentsDir, "grants", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no grants files: %v", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var n yaml.Node
		if err := yaml.Unmarshal(b, &n); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		merge(root.Content[0], n.Content[0])
	}
	b, err := yaml.Marshal(&root)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := localtest.Parse(t, b, all.Infos...)
	if err != nil {
		t.Fatalf("the shipped config does not load: %v", err)
	}
	return cfg
}

// merge merges mappings key by key; any other value replaces the one before.
func merge(dst, src *yaml.Node) {
	for i := 0; i < len(src.Content); i += 2 {
		k, v := src.Content[i], src.Content[i+1]
		found := false
		for j := 0; j < len(dst.Content); j += 2 {
			if dst.Content[j].Value != k.Value {
				continue
			}
			found = true
			if dst.Content[j+1].Kind == yaml.MappingNode && v.Kind == yaml.MappingNode {
				merge(dst.Content[j+1], v)
			} else {
				dst.Content[j+1] = v
			}
		}
		if !found {
			dst.Content = append(dst.Content, k, v)
		}
	}
}

func jsonResp(status int, v any) *core.Response {
	b, _ := json.Marshal(v)
	return &core.Response{Status: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: b}
}

// fakeGitHub answers REST calls by "METHOD /path" (the query is ignored) and
// GraphQL calls by the first registered substring of the query.
type fakeGitHub struct {
	mu      sync.Mutex
	rest    map[string]*core.Response
	graphql [][2]any // substring, response
	nodes   map[string]*core.Response
	calls   []any
}

func (f *fakeGitHub) on(key string, v any) { f.rest[key] = jsonResp(200, v) }

func (f *fakeGitHub) onGraphQL(substr string, data any) {
	f.graphql = append(f.graphql, [2]any{substr, jsonResp(200, map[string]any{"data": data})})
}

func (f *fakeGitHub) REST(_ context.Context, req core.RESTRequest) (*core.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	path, _, _ := strings.Cut(req.Path, "?")
	if r := f.rest[req.Method+" "+path]; r != nil {
		return r, nil
	}
	return jsonResp(404, map[string]any{"message": "Not Found"}), nil
}

func (f *fakeGitHub) GraphQL(_ context.Context, req core.GraphQLRequest) (*core.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	// The proxy's node resolution is the only query asking for __typename.
	if id, _ := req.Variables["id"].(string); strings.Contains(req.Query, "__typename") && f.nodes[id] != nil {
		return f.nodes[id], nil
	}
	for _, g := range f.graphql {
		if strings.Contains(req.Query, g[0].(string)) {
			return g[1].(*core.Response), nil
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
		case core.RESTRequest:
			if c.Token == core.TokenWrite {
				n++
			}
		case core.GraphQLRequest:
			if c.Token == core.TokenWrite {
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

func (f *fakeReviews) Deliver(_ context.Context, d ghapi.Delivery) (*core.Response, error) {
	f.got = append(f.got, d)
	return jsonResp(200, map[string]any{"id": 900, "html_url": "https://github.com/" + repo + "/pull/42#review-900"}), nil
}

type fakePusher struct{ got []core.PushRequest }

func (f *fakePusher) Push(_ context.Context, _ *core.Run, req core.PushRequest) (*core.PushResult, error) {
	f.got = append(f.got, req)
	return &core.PushResult{Pushed: req.Commit, Branch: req.Branch}, nil
}

type harness struct {
	t       *testing.T
	cfg     *config.Config
	st      *store.Store
	gh      *fakeGitHub
	snaps   *fakeSnapshots
	reviews *fakeReviews
	pusher  *fakePusher
	p       *proxy.Proxy
	ads     *localtest.Adapters // the connections, as the controller reaches them
}

func newHarness(t *testing.T, edit ...func(string) string) *harness {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	set, err := agentfile.LoadDir(agentsDir, testAdapters())
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{
		t: t, cfg: shippedConfig(t, edit...), st: st,
		gh:      &fakeGitHub{rest: map[string]*core.Response{}, nodes: map[string]*core.Response{}},
		snaps:   &fakeSnapshots{ci: ghclient.CI{State: ghclient.CISuccess}},
		reviews: &fakeReviews{}, pusher: &fakePusher{},
	}
	h.pr("alice")
	cfg := func() *config.Config { return h.cfg }
	agentSets := func(string) (*agentfile.Set, error) { return set, nil }
	clock := core.NewFakeClock(t0)
	hosts := host.New(host.Deps{Store: st, Config: cfg, AgentSets: agentSets, DataDir: h.cfg.Cluster.DataDir})
	// The github connection's adapter runs as its pod would, its API over the
	// test's fakes.
	deps := ghapi.Deps{
		GitHub: h.gh, Snapshots: h.snaps, Reviews: h.reviews, Pusher: h.pusher, Clock: clock,
		HTTP: &http.Client{Transport: roundTrip(func(*http.Request) (*http.Response, error) {
			return nil, errors.New("no network in tests")
		})},
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	h.ads = localtest.New(t, cfg, &loopback.Adapters{
		Infos: all.Infos,
		Host:  func(conn string) adapter.Host { return hosts.For(conn) },
		Open: func(_ context.Context, adp string, c adapter.Connection) (any, error) {
			if adp != ghadapter.Name {
				return nil, fmt.Errorf("no fake of adapter %s", adp)
			}
			return ghapi.New(c, deps)
		},
	}, hosts.Connection)
	h.p = proxy.New(proxy.Deps{
		Store: st, Config: cfg, AgentSets: agentSets, Clock: clock,
		API: func(ctx context.Context, conn string) (adapter.API, error) {
			hd, err := h.ads.Conns.Handle(ctx, conn)
			if err != nil {
				return nil, err
			}
			api, ok := adapter.As[adapter.API](hd)
			if !ok {
				return nil, fmt.Errorf("connection %s takes no calls", conn)
			}
			return api, nil
		},
	})
	return h
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// pr makes the subject PR #42 by author at head.
func (h *harness) pr(author string) *ghclient.PR {
	p := &ghclient.PR{Origin: "github", Repo: repo, Number: prNum, NodeID: "PR_42", Author: author, HeadSHA: head, State: "open", Mergeable: "MERGEABLE", RequestedEver: author != owner}
	h.snaps.snap = p
	return p
}

// issue makes the subject issue #7 by author.
func (h *harness) issue(author string, assignees ...string) *ghclient.Issue {
	is := &ghclient.Issue{Origin: "github", Repo: repo, Number: isNum, NodeID: "I_7", Author: author, State: "open", Assignees: assignees}
	h.snaps.snap = is
	return is
}

// run starts a running run of agent on the current subject and returns its token.
func (h *harness) run(agent string) (string, *core.Run) {
	h.t.Helper()
	s := h.snaps.snap
	token := fmt.Sprintf("token-%s-%d", agent, time.Now().UnixNano())
	r := &core.Run{
		Agent: agent, Subject: s.Key(), Trigger: "test", Version: s.Version(),
		Status: core.RunRunning, AgentsConfigMap: "jingles-agents-test", TokenHash: proxy.HashToken(token), CreatedAt: t0,
	}
	if err := h.st.CreateRun(context.Background(), r); err != nil {
		h.t.Fatal(err)
	}
	return token, r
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
func (h *harness) do(token, method, path string, body any) result {
	h.t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	url := "/github" + path
	if path == "/github/graphql" || path == "/github"+core.PushPath {
		url = path
	}
	req := httptest.NewRequest(method, url, rd)
	req.Header.Set(core.RunTokenHeader, "Bearer "+token)
	w := httptest.NewRecorder()
	h.p.ServeHTTP(w, req)
	return result{status: w.Code, body: w.Body.Bytes()}
}

func (h *harness) gql(token, query string, vars map[string]any) result {
	h.t.Helper()
	return h.do(token, http.MethodPost, "/github/graphql", map[string]any{"query": query, "variables": vars})
}

// last is the run's newest audit entry.
func (h *harness) last(r *core.Run) *core.AuditEntry {
	h.t.Helper()
	es, err := h.st.RunAudit(context.Background(), r.ID)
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
