// Package ghapitest runs the GitHub adapter's API behind the controller's api-proxy,
// store, and Hosts, over a fake GitHub.
package ghapitest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	"github.com/jgchn/jingles/adapterkit/yamlutil"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/ghconf"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/adapters/github/mirror"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/host"
	"github.com/jgchn/jingles/engine/internal/proxy"
	"github.com/jgchn/jingles/engine/internal/store"
)

const (
	repo  = "inference-sim/inference-sim"
	head  = "0123456789abcdef0123456789abcdef01234567"
	head2 = "89abcdef0123456789abcdef0123456789abcdef"
)

var (
	t0    = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)
	prKey = ghclient.Key("github", ghcore.KindPR, repo, 42)
)

// testConfig is loadtest's testdata (the example YAML) with testdata/extra.yaml
// merged over it.
func testConfig(t *testing.T) *config.Config {
	t.Helper()
	var root *yaml.Node
	for _, f := range []string{
		"../loadtest/testdata/base.yaml", "../loadtest/testdata/doc-grants.yaml",
		"../loadtest/testdata/doc-actions-scopes.yaml", "../loadtest/testdata/doc-verify-consented.yaml",
		"testdata/extra.yaml",
	} {
		b, err := os.ReadFile(filepath.FromSlash(f))
		if err != nil {
			t.Fatal(err)
		}
		var n yaml.Node
		if err := yaml.Unmarshal(b, &n); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if root == nil {
			root = n.Content[0]
			continue
		}
		merge(root, n.Content[0])
	}
	b, err := yaml.Marshal(root)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// raw is y, one action or scope, as config.yaml carries it to the adapter.
func raw(t *testing.T, y string) json.RawMessage {
	t.Helper()
	var n yaml.Node
	if err := yaml.Unmarshal([]byte(y), &n); err != nil {
		t.Fatal(err)
	}
	js, err := yamlutil.JSON(&n)
	if err != nil {
		t.Fatal(err)
	}
	return js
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

// fakeGitHub answers REST calls from a table keyed "METHOD /path" (with the query),
// and GraphQL calls from a func. Every call is recorded.
type fakeGitHub struct {
	mu      sync.Mutex
	rest    map[string]*ghcore.Response
	restErr map[string]error
	graphql func(req ghcore.GraphQLRequest) (*ghcore.Response, error)
	calls   []any // ghcore.RESTRequest or ghcore.GraphQLRequest
}

func newFakeGitHub() *fakeGitHub {
	return &fakeGitHub{rest: map[string]*ghcore.Response{}, restErr: map[string]error{}}
}

func jsonResp(status int, v any) *ghcore.Response {
	b, _ := json.Marshal(v)
	return &ghcore.Response{Status: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: b}
}

func (f *fakeGitHub) on(key string, status int, v any) { f.rest[key] = jsonResp(status, v) }

func (f *fakeGitHub) REST(_ context.Context, req ghcore.RESTRequest) (*ghcore.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	key := req.Method + " " + req.Path
	if err := f.restErr[key]; err != nil {
		return nil, err
	}
	if r := f.rest[key]; r != nil {
		return r, nil
	}
	return jsonResp(404, map[string]any{"message": "Not Found"}), nil
}

func (f *fakeGitHub) GraphQL(_ context.Context, req ghcore.GraphQLRequest) (*ghcore.Response, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	fn := f.graphql
	f.mu.Unlock()
	if fn == nil {
		return jsonResp(200, map[string]any{"errors": []any{map[string]any{"message": "no fake"}}}), nil
	}
	return fn(req)
}

// writes are the calls made with the write token.
func (f *fakeGitHub) writes() []any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []any
	for _, c := range f.calls {
		switch c := c.(type) {
		case ghcore.RESTRequest:
			if c.Token == ghcore.TokenWrite {
				out = append(out, c)
			}
		case ghcore.GraphQLRequest:
			if c.Token == ghcore.TokenWrite {
				out = append(out, c)
			}
		}
	}
	return out
}

// nodeAnswer is the node query's answer for a node of typ under repo#number.
func nodeAnswer(typ, r string, number int) *ghcore.Response {
	parent := map[string]any{"number": number, "repository": map[string]any{"nameWithOwner": r}}
	node := map[string]any{"__typename": typ}
	switch typ {
	case "IssueComment":
		node["issue"] = parent
	case "PullRequest", "Issue":
		node["number"], node["repository"] = number, parent["repository"]
	default:
		node["pullRequest"] = parent
	}
	return jsonResp(200, map[string]any{"data": map[string]any{"node": node}})
}

type fakeSnapshots struct {
	snap core.Snapshot
	ci   ghclient.CI
	// ignored records the ignore_checks of each CI call.
	ignored [][]string
}

func (f *fakeSnapshots) Subject(_ context.Context, _ core.SubjectKind, _ core.SubjectKey) (core.Snapshot, error) {
	return f.snap, nil
}

func (f *fakeSnapshots) CI(_ context.Context, _ core.SubjectKey, ignore []string) (ghclient.CI, error) {
	f.ignored = append(f.ignored, ignore)
	return f.ci, nil
}

type fakeReviews struct {
	got  []ghapi.Delivery
	resp *ghcore.Response
	err  error
}

func (f *fakeReviews) Deliver(_ context.Context, d ghapi.Delivery) (*ghcore.Response, error) {
	f.got = append(f.got, d)
	if f.err != nil {
		return nil, f.err
	}
	if f.resp != nil {
		return f.resp, nil
	}
	return jsonResp(200, map[string]any{"id": 900, "html_url": "https://github.com/r/pull/42#review-900"}), nil
}

type fakePusher struct {
	got []ghcore.PushRequest
	err error
}

func (f *fakePusher) Push(_ context.Context, _ *core.Run, req ghcore.PushRequest) (*ghcore.PushResult, error) {
	f.got = append(f.got, req)
	if f.err != nil {
		return nil, f.err
	}
	return &ghcore.PushResult{Pushed: req.Commit, Branch: "fix"}, nil
}

type fakeJudge struct {
	inputs [][]string
	answer bool
}

func (f *fakeJudge) Judge(_ context.Context, criteria string, input []string) (bool, error) {
	if !strings.Contains(criteria, "consent") {
		return false, errors.New("wrong criteria")
	}
	f.inputs = append(f.inputs, input)
	return f.answer, nil
}

type fakeVerifier struct {
	env     []map[string]string
	sources []string
	answer  bool
}

func (f *fakeVerifier) Verify(_ context.Context, req adapter.VerifyRequest) (bool, error) {
	f.env = append(f.env, req.Env)
	f.sources = append(f.sources, req.Source)
	return f.answer, nil
}

// roundTrip lets a test answer the proxy's own HTTP fetches (redirect targets).
type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

var agentFiles = map[string]string{
	agentfile.ClaudeMD:      "# Jingles\n",
	agentfile.ClusterPrompt: "# Cluster\n",
	"consent-criteria.md":   "Does this reply consent to being assigned?\n",
	"assigner.py":           "print('hi')\n",
	"pr-assigner.md": "---\nkind: agent\nname: pr-assigner\nruntime: script\nrun: assigner.py\n" +
		"source: { connection: github, kind: pr, every: 5m }\ntriggers:\n  new_pr: old == null\n---\n# When a PR needs my review\n",
}

type harness struct {
	t       *testing.T
	cfg     *config.Config
	st      *store.Store
	gh      *fakeGitHub
	snaps   *fakeSnapshots
	reviews *fakeReviews
	pusher  *fakePusher
	judge   *fakeJudge
	verify  *fakeVerifier
	clock   *core.FakeClock
	http    roundTrip
	// deps are each connection's; its adapter opens the connection's API over
	// them when it first opens, and again when h.cfg changes the connection.
	deps map[string]ghapi.Deps
	// hosts are the connections' Hosts, the controller's own over st.
	hosts *host.Hosts
	// vocab, when set, changes each API's vocabulary after it opens, for what
	// config.yaml would refuse at load.
	vocab func(*ghconf.Vocabulary)
	ads   *localtest.Adapters // the connections, as the controller reaches them
	pdeps proxy.Deps
	p     *proxy.Proxy
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	set, err := agentfile.Load(agentFiles, testAdapters())
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Problems) > 0 {
		t.Fatal(set.Problems)
	}
	h := &harness{
		t: t, cfg: testConfig(t), st: st, gh: newFakeGitHub(),
		snaps: &fakeSnapshots{snap: &ghclient.PR{
			Repo: repo, Number: 42, NodeID: "PR_42", AuthorLogin: "someone", HeadSHA: head, State: "open",
		}, ci: ghclient.CI{State: ghclient.CISuccess}},
		reviews: &fakeReviews{}, pusher: &fakePusher{}, judge: &fakeJudge{answer: true},
		verify: &fakeVerifier{answer: true}, clock: core.NewFakeClock(t0),
	}
	agentSets := func(name string) (*agentfile.Set, error) {
		if name != "jingles-agents-abc" {
			return nil, fmt.Errorf("no ConfigMap %s", name)
		}
		return set, nil
	}
	h.hosts = host.New(host.Deps{
		Store: st, Config: func() *config.Config { return h.cfg }, Verifier: h.verify, Judge: h.judge,
		AgentSets: agentSets, DataDir: h.cfg.Cluster.DataDir,
	})
	h.deps = map[string]ghapi.Deps{"github": {
		GitHub: h.gh, Snapshots: h.snaps, Reviews: h.reviews, Pusher: h.pusher,
		Mirrors: &mirror.Mirrors{DataDir: host.DataDir(h.cfg.Cluster.DataDir, "github")}, Clock: h.clock,
		HTTP: &http.Client{Transport: roundTrip(func(r *http.Request) (*http.Response, error) {
			if h.http == nil {
				return nil, errors.New("no network in tests")
			}
			return h.http(r)
		})},
		Sleep: func(context.Context, time.Duration) error { return nil },
	}}
	// Each connection's adapter runs as its pod would, its API over the
	// connection's deps.
	h.ads = localtest.New(t, func() *config.Config { return h.cfg }, &loopback.Adapters{
		Infos: []adapter.Info{ghadapter.Info(nil)},
		Host:  func(conn string) adapter.Host { return h.hosts.For(conn) },
		Open: func(_ context.Context, _ string, c adapter.Connection) (any, error) {
			d, ok := h.deps[c.Name]
			if !ok {
				return nil, fmt.Errorf("no deps for connection %s", c.Name)
			}
			api, err := ghapi.New(c, d)
			if err == nil && h.vocab != nil {
				h.vocab(api.Vocabulary())
			}
			return api, err
		},
	}, h.hosts.Connection)
	h.pdeps = proxy.Deps{
		Store: st, Config: func() *config.Config { return h.cfg }, AgentSets: agentSets, Clock: h.clock,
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
	}
	h.p = proxy.New(h.pdeps)
	return h
}

// issue makes the subject an issue.
func (h *harness) issue(number int, author string) {
	h.snaps.snap = &ghclient.Issue{Origin: "github", Repo: repo, Number: number, NodeID: "I_1", AuthorLogin: author, State: "open"}
}

// newRun creates a running run of agent on the snapshot's subject and returns its
// token.
func (h *harness) newRun(agent string) (string, *core.Run) {
	h.t.Helper()
	s := h.snaps.snap
	token := fmt.Sprintf("token-%s-%d", agent, time.Now().UnixNano())
	r := &core.Run{
		Agent: agent, Subject: s.Key(), Trigger: "new_code", Version: s.Version(),
		Status: core.RunRunning, AgentsConfigMap: "jingles-agents-abc", TokenHash: core.HashToken(token),
		CreatedAt: t0,
	}
	if err := h.st.CreateRun(context.Background(), r); err != nil {
		h.t.Fatal(err)
	}
	return token, r
}

type result struct {
	status int
	body   []byte
	header http.Header
}

func (r result) refused() string {
	var ref core.Refusal
	_ = json.Unmarshal(r.body, &ref)
	return ref.Refused
}

// do sends one request to the proxy. body is JSON-encoded unless it is a string.
func (h *harness) do(token, method, path string, body any) result {
	h.t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		js, err := json.Marshal(b)
		if err != nil {
			h.t.Fatal(err)
		}
		rd = bytes.NewReader(js)
	}
	req := httptest.NewRequest(method, path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	h.p.ServeHTTP(w, req)
	return result{status: w.Code, body: w.Body.Bytes(), header: w.Header()}
}

func (h *harness) gql(token, query string, vars map[string]any) result {
	h.t.Helper()
	return h.do(token, "POST", "/github/graphql", map[string]any{"query": query, "variables": vars})
}

// audit is the run's audit log.
func (h *harness) audit(runID int64) []*core.AuditEntry {
	h.t.Helper()
	es, err := h.st.RunAudit(context.Background(), runID)
	if err != nil {
		h.t.Fatal(err)
	}
	return es
}

func (h *harness) last(runID int64) *core.AuditEntry {
	h.t.Helper()
	es := h.audit(runID)
	if len(es) == 0 {
		h.t.Fatal("no audit entries")
	}
	return es[len(es)-1]
}
