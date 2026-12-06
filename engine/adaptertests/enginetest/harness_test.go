// Package enginetest runs the engine through the GitHub adapter over a fake
// GitHub: the scenarios that keep GitHub parity, on the shipped agent files. The
// engine's own tests run on a fake adapter, so the core imports no adapter.
package enginetest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapters/github/client"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/engine/adaptertests/all"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/engine"
	"github.com/jgchn/jingles/engine/internal/host"
	"github.com/jgchn/jingles/engine/internal/k8s"
	"github.com/jgchn/jingles/engine/internal/store"
)

const (
	owner = "jgchn"
	repo  = "inference-sim/inference-sim"
	shaA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	shaB  = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	shaC  = "cccccccccccccccccccccccccccccccccccccccc"
)

// t0 is 10:00 in New York, outside the default quiet hours (20:00 to 08:00).
var t0 = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

// agentsDir holds the agent files and grants that ship: the scenarios run on them.
var agentsDir = filepath.Join("..", "..", "..", "config", "agents")

// The shipped agent files, as the engine loads them.
var (
	reviewerMD = shipped("pr-reviewer.md")
	fixerMD    = shipped("pr-fixer.md")
)

func shipped(name string) string {
	b, err := os.ReadFile(filepath.Join(agentsDir, name))
	if err != nil {
		panic(err)
	}
	return string(b)
}

// testConfigYAML is the cluster part of config.yaml; newHarness merges the
// shipped grants files into it, as deploy does.
const testConfigYAML = `
owner: jgchn
connections:
  github:
    adapter: github
    repos: [inference-sim/inference-sim]
    settings: { posting: { default: auto }, review: { ignore_checks: [codecov/patch] } }
llm: { base_url: "http://litellm" }
images: { agent: agent-img, sandbox: sandbox-img }
limits: { agent_jobs: 8 }
cluster: { data_dir: "DATADIR" }
`

// withGrants merges every config/agents/grants/*.yaml into cfg.
func withGrants(t *testing.T, cfg string) []byte {
	t.Helper()
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(cfg), &root); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(agentsDir, "grants", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no grants files: %v", err)
	}
	for _, f := range files {
		var n yaml.Node
		if err := yaml.Unmarshal([]byte(shipped(filepath.Join("grants", filepath.Base(f)))), &n); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		mergeYAML(root.Content[0], n.Content[0])
	}
	b, err := yaml.Marshal(&root)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mergeYAML(dst, src *yaml.Node) {
	for i := 0; i < len(src.Content); i += 2 {
		k, v := src.Content[i], src.Content[i+1]
		found := false
		for j := 0; j < len(dst.Content); j += 2 {
			if dst.Content[j].Value == k.Value {
				found = true
				if dst.Content[j+1].Kind == yaml.MappingNode && v.Kind == yaml.MappingNode {
					mergeYAML(dst.Content[j+1], v)
				} else {
					dst.Content[j+1] = v
				}
			}
		}
		if !found {
			dst.Content = append(dst.Content, k, v)
		}
	}
}

type harness struct {
	t       *testing.T
	ctx     context.Context
	e       *engine.Engine
	st      *store.Store
	gh      *fakeGitHub            // the github connection's
	fakes   map[string]*fakeGitHub // by connection
	l       *fakeLauncher
	sets    *fakeSets
	clock   *core.FakeClock
	alerts  *recordSink
	pings   *recordSink
	gate    *fakeGate
	cfg     *config.Config
	dataDir string
	deps    engine.Deps
	// mirrors are the github connection's; reviews its review delivery, nil for
	// none.
	mirrors *fakeMirrors
	reviews adapter.Upkeep
	ads     *localtest.Adapters
}

// config is the test's config as its adapters checked it.
func (h *harness) config() *config.Config { return h.ads.Config() }

// newHarness builds an engine on fakes and a real store in a temp dir. edit may
// change the config YAML and the agent files before they load.
func newHarness(t *testing.T, edits ...func(cfgYAML *string, files map[string]string)) *harness {
	t.Helper()
	dataDir := t.TempDir()
	cfgYAML := strings.ReplaceAll(testConfigYAML, "DATADIR", dataDir)
	files := map[string]string{
		agentfile.ClaudeMD: "Shared.", agentfile.ClusterPrompt: "Cluster.",
		"pr-reviewer.md": reviewerMD, "pr-fixer.md": fixerMD, "pr-ci-rerunner.md": shipped("pr-ci-rerunner.md"),
		"issue-reviewer.md": shipped("issue-reviewer.md"), "issue-implementer.md": shipped("issue-implementer.md"),
		"pr-handoff.md": shipped("pr-handoff.md"), "handoff.py": shipped("handoff.py"),
	}
	for _, e := range edits {
		e(&cfgYAML, files)
	}
	cfg, err := config.Parse(withGrants(t, cfgYAML))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(context.Background(), filepath.Join(dataDir, "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := &harness{
		t: t, ctx: context.Background(), st: st, cfg: cfg, dataDir: dataDir,
		gh: newFakeGitHub(), l: newFakeLauncher(), clock: core.NewFakeClock(t0),
		alerts: &recordSink{}, pings: &recordSink{}, gate: &fakeGate{yes: true},
	}
	h.fakes = map[string]*fakeGitHub{"github": h.gh}
	h.mirrors = &fakeMirrors{dataDir: dataDir}
	hosts := host.New(host.Deps{Store: st, Config: h.config, DataDir: dataDir})
	// Each connection's adapter runs as its pod would, over the test's fakes.
	h.ads = localtest.New(t, func() *config.Config { return h.cfg }, &loopback.Adapters{
		Infos: all.Infos,
		Host:  func(conn string) adapter.Host { return hosts.For(conn) },
		Open: func(_ context.Context, adp string, c adapter.Connection) (any, error) {
			if adp != ghadapter.Name {
				return nil, fmt.Errorf("no fake of adapter %s", adp)
			}
			if h.fakes[c.Name] == nil {
				h.fakes[c.Name] = newFakeGitHub()
			}
			d := ghadapter.Deps{Mirrors: h.mirrors, Clock: h.clock}
			if c.Name == "github" {
				d.Reviews = func(ghadapter.API) adapter.Upkeep { return h.reviews }
			}
			return ghadapter.New(c, h.fakes[c.Name], d)
		},
	}, hosts.Connection)
	st.Schemas = h.ads.Registry.Schema
	set, err := agentfile.Load(files, h.ads.Registry)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Problems) > 0 {
		t.Fatalf("agent problems: %v", set.Problems)
	}
	h.sets = &fakeSets{name: "agents-1", sets: map[string]*agentfile.Set{"agents-1": set}}
	h.deps = engine.Deps{
		Store: st, Launcher: h.l, Agents: h.sets,
		Sources: h.ads.Conns, Registry: h.ads.Registry,
		Config: h.config,
		Gate:   h.gate, Alerts: h.alerts, Pings: h.pings, Clock: h.clock,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	h.e = engine.New(h.deps)
	return h
}

// step runs one engine pass a minute after the last, so every watch is due.
func (h *harness) step() {
	h.t.Helper()
	h.clock.Advance(time.Minute)
	h.e.Step(h.ctx)
}

// at moves the clock to t0+d and steps.
// mergeable is PR n's stored mergeable state, as the adapter reads it.
func (h *harness) mergeable(n int) string {
	h.t.Helper()
	snap, err := h.st.GetSubject(h.ctx, key(n))
	if err != nil {
		h.t.Fatal(err)
	}
	pr, err := rpc.Local(snap.(*rpc.Snapshot).Wire())
	if err != nil {
		h.t.Fatal(err)
	}
	return pr.(*ghclient.PR).Mergeable
}

func (h *harness) at(d time.Duration) {
	h.t.Helper()
	h.clock.Advance(t0.Add(d).Sub(h.clock.Now()))
	h.e.Step(h.ctx)
}

// runs are the runs on PR or issue n, oldest first: GitHub numbers both from one
// sequence, so only one kind has any.
func (h *harness) runs(n int) []*core.Run {
	h.t.Helper()
	var rs []*core.Run
	for _, k := range []core.SubjectKey{key(n), issueKey(n)} {
		got, err := h.st.SubjectRuns(h.ctx, k, "", 100)
		if err != nil {
			h.t.Fatal(err)
		}
		rs = append(rs, got...)
	}
	slices.SortFunc(rs, func(a, b *core.Run) int { return int(a.ID - b.ID) })
	return rs
}

// summary is each run as "agent/trigger/status/head".
func (h *harness) summary(n int) []string {
	var out []string
	for _, r := range h.runs(n) {
		out = append(out, fmt.Sprintf("%s/%s/%s/%s", strings.TrimPrefix(r.Agent, "pr-"), r.Trigger, r.Status, (r.Version + "-")[:1]))
	}
	return out
}

func (h *harness) wantRuns(n int, want ...string) {
	h.t.Helper()
	if got := h.summary(n); !slices.Equal(got, want) {
		h.t.Errorf("runs on #%d = %q, want %q", n, got, want)
	}
}

// finish makes the active run on #n end with a result line state (and detail),
// then steps so the engine collects it.
func (h *harness) finish(n int, state, detail string, opts ...func(*core.Run)) *core.Run {
	h.t.Helper()
	r := h.running(n)
	for _, o := range opts {
		o(r)
	}
	h.writeResult(r.ID, core.RunResult{EndState: state, Detail: detail, CostUSD: 0.5})
	h.l.phase[r.ID] = core.JobSucceeded
	h.e.Step(h.ctx)
	got, _ := h.st.GetRun(h.ctx, r.ID)
	return got
}

func (h *harness) running(n int) *core.Run {
	h.t.Helper()
	for _, r := range h.runs(n) {
		if r.Status == core.RunRunning {
			return r
		}
	}
	h.t.Fatalf("no running run on #%d: %q", n, h.summary(n))
	return nil
}

func (h *harness) writeResult(id int64, res core.RunResult) {
	h.t.Helper()
	dir := k8s.RunDir(h.dataDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		h.t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	if err := os.WriteFile(filepath.Join(dir, core.ResultFile), b, 0o644); err != nil {
		h.t.Fatal(err)
	}
}

// pushed records, as api-proxy and the push built-in would, that run r pushed sha.
func (h *harness) pushed(sha string) func(*core.Run) {
	return func(r *core.Run) {
		h.audit(r, &core.AuditEntry{Action: "pr.push", Path: "/github" + core.PushPath, Outcome: core.AuditOK, ResponseID: sha, Version: sha})
		if err := h.st.MarkRunPushed(h.ctx, r.ID); err != nil {
			h.t.Fatal(err)
		}
	}
}

// commented records that run r posted a comment.
func (h *harness) commented(r *core.Run) {
	h.audit(r, &core.AuditEntry{Action: "pr.comment", Method: "POST", Path: "/github/repos/x", Outcome: core.AuditOK})
}

func (h *harness) audit(r *core.Run, e *core.AuditEntry) {
	h.t.Helper()
	e.RunID, e.At, e.Agent, e.Subject = r.ID, h.clock.Now(), r.Agent, r.Subject
	if err := h.st.AppendAudit(h.ctx, e); err != nil {
		h.t.Fatal(err)
	}
}

func (h *harness) agentSubject(agent string, n int) *store.AgentSubject {
	h.t.Helper()
	k := key(n)
	if _, ok := h.gh.issues[n]; ok {
		k = issueKey(n)
	}
	st, err := h.st.GetAgentSubject(h.ctx, agent, k)
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

func key(n int) core.SubjectKey      { return ghclient.Key("github", core.KindPR, repo, n) }
func issueKey(n int) core.SubjectKey { return ghclient.Key("github", core.KindIssue, repo, n) }

// PR snapshots.

type prOpt func(*ghclient.PR)

// pr is someone else's open PR requesting my review, at head A, mergeable, with
// no checks.
func pr(n int, opts ...prOpt) *ghclient.PR {
	p := &ghclient.PR{
		Repo: repo, Number: n, Title: "Fix it", Author: "alice", HeadSHA: shaA, State: "open",
		Mergeable: "MERGEABLE", RequestedNow: true, RequestedEver: true,
		LastRequestedAt: t0.Add(-time.Hour), UpdatedAt: t0.Add(-time.Hour),
	}
	for _, o := range opts {
		o(p)
	}
	p.CI = ghclient.ComputeCI(p.CI.Checks, p.CI.HeldRuns, nil)
	return p
}

func mine(p *ghclient.PR) { p.Author, p.RequestedNow, p.RequestedEver = owner, false, false }
func notRequested(p *ghclient.PR) {
	p.RequestedNow, p.RequestedEver, p.LastRequestedAt = false, false, time.Time{}
}
func head(sha string) prOpt    { return func(p *ghclient.PR) { p.HeadSHA = sha } }
func state(s string) prOpt     { return func(p *ghclient.PR) { p.State = s } }
func mergeable(m string) prOpt { return func(p *ghclient.PR) { p.Mergeable = m } }
func human(at time.Time) prOpt { return func(p *ghclient.PR) { p.HumanActivityAt = at } }
func requested(at time.Time) prOpt {
	return func(p *ghclient.PR) { p.LastRequestedAt, p.RequestedEver = at, true }
}
func updated(at time.Time) prOpt { return func(p *ghclient.PR) { p.UpdatedAt = at } }
func checks(cs ...ghclient.CheckRun) prOpt {
	return func(p *ghclient.PR) { p.CI.Checks = cs }
}
func heldRun(p *ghclient.PR) {
	p.CI.HeldRuns = []ghclient.HeldRun{{ID: 9, Name: "CI", Path: ".github/workflows/ci.yml"}}
}

var (
	pending = ghclient.CheckRun{Name: "test", Status: "in_progress"}
	green   = ghclient.CheckRun{Name: "test", Status: "completed", Conclusion: "success"}
	red     = ghclient.CheckRun{Name: "test", Status: "completed", Conclusion: "failure"}
)

// Fakes.

type fakeGitHub struct {
	mu        sync.Mutex
	prs       map[int]*ghclient.PR
	issues    map[int]*ghclient.Issue
	version   map[int]int
	listed    map[int]int
	marked    map[int][]ghclient.Posted
	rest      []core.RESTRequest
	restResp  map[string]*core.Response // "METHOD path-without-query"
	snapOpts  []ghclient.SnapshotOptions
	snapErr   map[int]error
	listErr   map[string]error // by repo
	closedErr error
	rechecks  []ghclient.Ref
}

func newFakeGitHub() *fakeGitHub {
	return &fakeGitHub{prs: map[int]*ghclient.PR{}, issues: map[int]*ghclient.Issue{}, version: map[int]int{}, listed: map[int]int{},
		marked: map[int][]ghclient.Posted{}, restResp: map[string]*core.Response{}, snapErr: map[int]error{},
		listErr: map[string]error{}}
}

// set changes a PR on "GitHub": the next listing reports it changed.
func (f *fakeGitHub) set(p *ghclient.PR) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prs[p.Number] = p
	f.version[p.Number]++
}

// quietly changes a PR without updated_at moving: CI and mergeable do that.
func (f *fakeGitHub) quietly(p *ghclient.PR) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prs[p.Number] = p
}

func (f *fakeGitHub) ListPRs(_ context.Context, r string) (*ghclient.Listing, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := f.listErr[r]; err != nil {
		return nil, err
	}
	out := &ghclient.Listing{}
	for _, n := range slices.Sorted(maps.Keys(f.prs)) {
		k := ghclient.Ref{Repo: r, Number: n}
		open := f.prs[n].State == "open"
		if open {
			out.Open = append(out.Open, k)
		}
		if f.listed[n] != f.version[n] {
			out.Changed = append(out.Changed, k)
		}
		f.listed[n] = f.version[n]
	}
	return out, nil
}

func (f *fakeGitHub) ListIssues(_ context.Context, r string) (*ghclient.Listing, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := &ghclient.Listing{}
	for _, n := range slices.Sorted(maps.Keys(f.issues)) {
		k := ghclient.Ref{Repo: r, Number: n}
		if f.issues[n].State == "open" {
			out.Open = append(out.Open, k)
		}
		if f.listed[n] != f.version[n] {
			out.Changed = append(out.Changed, k)
		}
		f.listed[n] = f.version[n]
	}
	return out, nil
}

// ListClosed lists nothing: the fake's open listings already report every change,
// closed or not.
func (f *fakeGitHub) ListClosed(context.Context, core.SubjectKind, string, time.Time) (*ghclient.Listing, error) {
	if f.closedErr != nil {
		return nil, f.closedErr
	}
	return &ghclient.Listing{}, nil
}

// setIssue changes an issue on "GitHub"; issue numbers must not be PR numbers.
func (f *fakeGitHub) setIssue(is *ghclient.Issue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issues[is.Number] = is
	f.version[is.Number]++
}

// quietIssue changes an issue without updated_at moving: reactions do that.
func (f *fakeGitHub) quietIssue(is *ghclient.Issue) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.issues[is.Number] = is
}

func (f *fakeGitHub) Snapshot(_ context.Context, kind core.SubjectKind, k ghclient.Ref, opts ghclient.SnapshotOptions) (core.Snapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.snapOpts = append(f.snapOpts, opts)
	if err := f.snapErr[k.Number]; err != nil {
		return nil, err
	}
	if kind == core.KindIssue {
		is, ok := f.issues[k.Number]
		if !ok {
			return nil, errors.New("no such issue")
		}
		cp := *is
		return &cp, nil
	}
	p, ok := f.prs[k.Number]
	if !ok {
		return nil, errors.New("no such PR")
	}
	cp := *p
	return &cp, nil
}

func (f *fakeGitHub) Recheck(_ core.SubjectKind, k ghclient.Ref) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rechecks = append(f.rechecks, k)
	f.listed[k.Number] = -1
}

func (f *fakeGitHub) MarkedReviews(_ context.Context, k ghclient.Ref) ([]ghclient.Posted, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.marked[k.Number]), nil
}

// fakeMirrors records each mirror fetch; sync, when set, decides its outcome.
type fakeMirrors struct {
	dataDir string
	synced  []string
	sync    func(repo string) error
}

func (m *fakeMirrors) Dir(repo string) string {
	return filepath.Join(m.dataDir, "mirrors", repo+".git")
}

func (m *fakeMirrors) Sync(_ context.Context, repo, _ string) error {
	m.synced = append(m.synced, repo)
	if m.sync != nil {
		return m.sync(repo)
	}
	return nil
}

func (f *fakeGitHub) REST(_ context.Context, r core.RESTRequest) (*core.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rest = append(f.rest, r)
	path, _, _ := strings.Cut(r.Path, "?")
	if resp := f.restResp[r.Method+" "+path]; resp != nil {
		return resp, nil
	}
	return &core.Response{Status: 200, Body: []byte("[]")}, nil
}

func (f *fakeGitHub) GraphQL(context.Context, core.GraphQLRequest) (*core.Response, error) {
	return nil, errors.New("no GraphQL in engine tests")
}

// writes are the REST calls other than GETs, as "METHOD path".
func (f *fakeGitHub) writes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, r := range f.rest {
		if r.Method != "GET" {
			out = append(out, r.Method+" "+r.Path)
		}
	}
	return out
}

type fakeLauncher struct {
	launched []core.LaunchSpec
	phase    map[int64]core.JobPhase
	jobs     map[int64]core.JobPhase // AgentJobs at startup
	canceled []int64
	cleaned  []int64
	failNext error
	failFor  map[int]error             // every launch on #n fails
	tried    []int                     // the subject of every launch, failed or not
	active   map[int64]core.SubjectKey // the Reconcile argument
}

func newFakeLauncher() *fakeLauncher {
	return &fakeLauncher{phase: map[int64]core.JobPhase{}, jobs: map[int64]core.JobPhase{}, failFor: map[int]error{}}
}

func (l *fakeLauncher) Launch(_ context.Context, spec core.LaunchSpec) error {
	l.tried = append(l.tried, ghclient.RefOf(spec.Run.Subject).Number)
	if err := l.failNext; err != nil {
		l.failNext = nil
		return err
	}
	if err := l.failFor[ghclient.RefOf(spec.Run.Subject).Number]; err != nil {
		return err
	}
	l.launched = append(l.launched, spec)
	l.phase[spec.Run.ID] = core.JobRunning
	return nil
}

func (l *fakeLauncher) Phase(_ context.Context, id int64) (core.JobPhase, error) {
	if p, ok := l.phase[id]; ok {
		return p, nil
	}
	return core.JobMissing, nil
}

func (l *fakeLauncher) Cancel(_ context.Context, id int64) error {
	l.canceled = append(l.canceled, id)
	l.phase[id] = core.JobFailed
	return nil
}

func (l *fakeLauncher) Cleanup(_ context.Context, run core.Run) error {
	l.cleaned = append(l.cleaned, run.ID)
	return nil
}

func (l *fakeLauncher) AgentJobs(context.Context) (map[int64]core.JobPhase, error) {
	return l.jobs, nil
}

func (l *fakeLauncher) Reconcile(_ context.Context, active map[int64]core.SubjectKey) error {
	l.active = active
	return nil
}

type fakeSets struct {
	name   string
	sets   map[string]*agentfile.Set
	pruned int
}

func (s *fakeSets) Current() (string, *agentfile.Set) { return s.name, s.sets[s.name] }

func (s *fakeSets) Lookup(name string) (*agentfile.Set, bool) {
	set, ok := s.sets[name]
	return set, ok
}

func (s *fakeSets) Prune(ctx context.Context, kept int, pinned func(context.Context) (map[string]bool, error)) ([]string, error) {
	s.pruned++
	_, err := pinned(ctx)
	return nil, err
}

type recordSink struct {
	mu   sync.Mutex
	sent []core.Alert
}

func (r *recordSink) Send(_ context.Context, a core.Alert) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sent = append(r.sent, a)
	return nil
}

func (r *recordSink) kinds() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, a := range r.sent {
		out = append(out, a.Kind)
	}
	return out
}

type fakeGate struct {
	yes   bool
	err   error
	calls int
}

func (g *fakeGate) Gate(context.Context, string, map[string]any) (bool, error) {
	g.calls++
	return g.yes, g.err
}

type countingBuiltin struct{ ticks int }

func (b *countingBuiltin) Tick(context.Context) error      { b.ticks++; return nil }
func (b *countingBuiltin) Reconcile(context.Context) error { return nil }
