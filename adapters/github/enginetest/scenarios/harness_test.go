// Package scenarios runs the engine through the GitHub adapter over a fake
// GitHub: the scenarios that keep GitHub parity, on the shipped agent files. The
// engine's own tests run on a fake adapter, so the core imports no adapter.
package scenarios

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/enginetest/shipped"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/engine/harness"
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

// The shipped agent files, as the engine loads them.
var (
	reviewerMD = agentFile("pr-reviewer.md")
	fixerMD    = agentFile("pr-fixer.md")
)

func agentFile(name string) string {
	b, err := os.ReadFile(filepath.Join(shipped.AgentsDir, name))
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
    scope: [inference-sim/inference-sim]
    settings: { posting: { default: auto }, review: { ignore_checks: [codecov/patch] } }
llm: { base_url: "http://litellm" }
images: { agent: agent-img, sandbox: sandbox-img }
limits: { agent_jobs: 8 }
`

type ghHarness struct {
	*harness.Harness
	t     *testing.T
	gh    *fakeGitHub            // the github connection's
	fakes map[string]*fakeGitHub // by connection
	// mirrors are the github connection's; reviews its review delivery, nil for
	// none.
	mirrors *fakeMirrors
	reviews adapter.Upkeep
}

// newHarness builds an engine over a fake GitHub and a real store in a temp
// dir. edit may change the config YAML and the agent files before they load.
func newHarness(t *testing.T, edits ...func(cfgYAML *string, files map[string]string)) *ghHarness {
	t.Helper()
	cfgYAML := testConfigYAML
	files := map[string]string{
		"pr-reviewer.md": reviewerMD, "pr-fixer.md": fixerMD, "pr-ci-rerunner.md": agentFile("pr-ci-rerunner.md"),
		"issue-reviewer.md": agentFile("issue-reviewer.md"), "issue-implementer.md": agentFile("issue-implementer.md"),
		"pr-handoff.md": agentFile("pr-handoff.md"), "handoff.py": agentFile("handoff.py"),
	}
	for _, e := range edits {
		e(&cfgYAML, files)
	}
	h := &ghHarness{t: t, gh: newFakeGitHub(), mirrors: &fakeMirrors{}}
	h.fakes = map[string]*fakeGitHub{"github": h.gh}
	h.Harness = harness.New(t, harness.Options{
		Infos: []adapter.Info{ghadapter.Info(nil)}, ConfigYAML: string(shipped.Config(t, cfgYAML)),
		Files: files, AgentSet: "agents-1", Now: t0,
		// Each connection's adapter runs as its pod would, over the test's fakes.
		Open: func(_ context.Context, _ string, c adapter.Connection) (any, error) {
			if h.fakes[c.Name] == nil {
				h.fakes[c.Name] = newFakeGitHub()
			}
			d := ghadapter.Deps{Mirrors: h.mirrors, Clock: h.Clock}
			if c.Name == "github" {
				h.mirrors.dataDir = c.DataDir
				d.Reviews = func(ghadapter.API) adapter.Upkeep { return h.reviews }
			}
			return ghadapter.New(c, h.fakes[c.Name], d)
		},
	})
	return h
}

// step runs one engine pass a minute after the last, so every watch is due.
func (h *ghHarness) step() {
	h.t.Helper()
	h.Step()
}

// at moves the clock to t0+d and steps.
// mergeable is PR n's stored mergeable state, as the adapter reads it.
func (h *ghHarness) mergeable(n int) string {
	h.t.Helper()
	snap, err := h.Store().GetSubject(h.Ctx, key(n))
	if err != nil {
		h.t.Fatal(err)
	}
	pr, err := rpc.Local(snap.(*rpc.Snapshot).Wire())
	if err != nil {
		h.t.Fatal(err)
	}
	return pr.(*ghclient.PR).Mergeable
}

func (h *ghHarness) at(d time.Duration) {
	h.t.Helper()
	h.At(t0, d)
}

// runs are the runs on PR or issue n, oldest first: GitHub numbers both from one
// sequence, so only one kind has any.
func (h *ghHarness) runs(n int) []*core.Run {
	h.t.Helper()
	var rs []*core.Run
	for _, k := range []core.SubjectKey{key(n), issueKey(n)} {
		got, err := h.Store().SubjectRuns(h.Ctx, k, "", 100)
		if err != nil {
			h.t.Fatal(err)
		}
		rs = append(rs, got...)
	}
	slices.SortFunc(rs, func(a, b *core.Run) int { return int(a.ID - b.ID) })
	return rs
}

// summary is each run as "agent/trigger/status/head".
func (h *ghHarness) summary(n int) []string {
	var out []string
	for _, r := range h.runs(n) {
		out = append(out, fmt.Sprintf("%s/%s/%s/%s", strings.TrimPrefix(r.Agent, "pr-"), r.Trigger, r.Status, (r.Version + "-")[:1]))
	}
	return out
}

func (h *ghHarness) wantRuns(n int, want ...string) {
	h.t.Helper()
	if got := h.summary(n); !slices.Equal(got, want) {
		h.t.Errorf("runs on #%d = %q, want %q", n, got, want)
	}
}

// finish makes the active run on #n end with a result line state (and detail),
// then steps so the engine collects it.
func (h *ghHarness) finish(n int, state, detail string, opts ...func(*core.Run)) *core.Run {
	h.t.Helper()
	r := h.running(n)
	for _, o := range opts {
		o(r)
	}
	return h.Finish(r.ID, core.RunResult{EndState: state, Detail: detail, CostUSD: 0.5})
}

func (h *ghHarness) running(n int) *core.Run {
	h.t.Helper()
	for _, r := range h.runs(n) {
		if r.Status == core.RunRunning {
			return r
		}
	}
	h.t.Fatalf("no running run on #%d: %q", n, h.summary(n))
	return nil
}

// tried is the subject number of every launch, failed or not.
func (h *ghHarness) tried() []int {
	var out []int
	for _, spec := range h.Launcher.Tried {
		out = append(out, ghclient.RefOf(spec.Run.Subject).Number)
	}
	return out
}

// pushed records, as api-proxy and the push built-in would, that run r pushed sha.
func (h *ghHarness) pushed(sha string) func(*core.Run) {
	return func(r *core.Run) {
		h.audit(r, &core.AuditEntry{Action: "pr.push", Path: "/github" + ghcore.PushPath, Outcome: core.AuditOK, ResponseID: sha, Version: sha})
		if err := h.Store().MarkRunPushed(h.Ctx, r.ID); err != nil {
			h.t.Fatal(err)
		}
	}
}

// commented records that run r posted a comment.
func (h *ghHarness) commented(r *core.Run) {
	h.audit(r, &core.AuditEntry{Action: "pr.comment", Method: "POST", Path: "/github/repos/x", Outcome: core.AuditOK})
}

func (h *ghHarness) audit(r *core.Run, e *core.AuditEntry) {
	h.t.Helper()
	e.RunID, e.At, e.Agent, e.Subject = r.ID, h.Clock.Now(), r.Agent, r.Subject
	if err := h.Store().AppendAudit(h.Ctx, e); err != nil {
		h.t.Fatal(err)
	}
}

func (h *ghHarness) agentSubject(agent string, n int) *harness.AgentSubject {
	h.t.Helper()
	k := key(n)
	if _, ok := h.gh.issues[n]; ok {
		k = issueKey(n)
	}
	st, err := h.Store().GetAgentSubject(h.Ctx, agent, k)
	if err != nil {
		h.t.Fatal(err)
	}
	return st
}

func key(n int) core.SubjectKey      { return ghclient.Key("github", ghcore.KindPR, repo, n) }
func issueKey(n int) core.SubjectKey { return ghclient.Key("github", ghcore.KindIssue, repo, n) }

// PR snapshots.

type prOpt func(*ghclient.PR)

// pr is someone else's open PR requesting my review, at head A, mergeable, with
// no checks.
func pr(n int, opts ...prOpt) *ghclient.PR {
	p := &ghclient.PR{
		Repo: repo, Number: n, Title: "Fix it", AuthorLogin: "alice", HeadSHA: shaA, State: "open",
		Mergeable: "MERGEABLE", RequestedNow: true, RequestedEver: true,
		LastRequestedAt: t0.Add(-time.Hour), UpdatedAt: t0.Add(-time.Hour),
	}
	for _, o := range opts {
		o(p)
	}
	p.CI = ghclient.ComputeCI(p.CI.Checks, p.CI.HeldRuns, nil)
	return p
}

func mine(p *ghclient.PR) { p.AuthorLogin, p.RequestedNow, p.RequestedEver = owner, false, false }
func notRequested(p *ghclient.PR) {
	p.RequestedNow, p.RequestedEver, p.LastRequestedAt = false, false, time.Time{}
}
func head(sha string) prOpt        { return func(p *ghclient.PR) { p.HeadSHA = sha } }
func state(s string) prOpt         { return func(p *ghclient.PR) { p.State = s } }
func mergeable(m string) prOpt     { return func(p *ghclient.PR) { p.Mergeable = m } }
func human(at time.Time) prOpt     { return func(p *ghclient.PR) { p.HumanActivityAt = at } }
func mentioned(at time.Time) prOpt { return func(p *ghclient.PR) { p.MentionedAt = at } }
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
	rest      []ghcore.RESTRequest
	restResp  map[string]*ghcore.Response // "METHOD path-without-query"
	snapOpts  []ghclient.SnapshotOptions
	snapErr   map[int]error
	listErr   map[string]error // by repo
	closedErr error
	rechecks  []ghclient.Ref
}

func newFakeGitHub() *fakeGitHub {
	return &fakeGitHub{prs: map[int]*ghclient.PR{}, issues: map[int]*ghclient.Issue{}, version: map[int]int{}, listed: map[int]int{},
		marked: map[int][]ghclient.Posted{}, restResp: map[string]*ghcore.Response{}, snapErr: map[int]error{},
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
	if kind == ghcore.KindIssue {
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

func (f *fakeGitHub) REST(_ context.Context, r ghcore.RESTRequest) (*ghcore.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rest = append(f.rest, r)
	path, _, _ := strings.Cut(r.Path, "?")
	if resp := f.restResp[r.Method+" "+path]; resp != nil {
		return resp, nil
	}
	return &ghcore.Response{Status: 200, Body: []byte("[]")}, nil
}

func (f *fakeGitHub) GraphQL(context.Context, ghcore.GraphQLRequest) (*ghcore.Response, error) {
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

type countingBuiltin struct{ ticks int }

func (b *countingBuiltin) Tick(context.Context) error      { b.ticks++; return nil }
func (b *countingBuiltin) Reconcile(context.Context) error { return nil }

func (f *fakeGitHub) Seed(map[core.SubjectKey]core.Snapshot) {}

// PRMoved says every PR moved, so mine is snapshotted every cycle as before.
func (f *fakeGitHub) PRMoved(context.Context, *ghclient.PR) (bool, error) { return true, nil }
