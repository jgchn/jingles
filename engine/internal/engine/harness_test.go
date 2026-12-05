package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/k8s"
	"github.com/jgchn/jingles/engine/internal/store"
)

// t0 is 10:00 in New York, outside the default quiet hours (20:00 to 08:00).
var t0 = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

// testConfigYAML is a config.yaml with one connection, of the fake adapter, and
// the watcher's grant on it.
const testConfigYAML = `
owner: jgchn
connections:
  fake: { adapter: fake, repos: [fake/all] }
llm: { base_url: "http://litellm" }
images: { agent: agent-img, sandbox: sandbox-img }
limits: { agent_jobs: 8 }
cluster: { data_dir: "DATADIR" }
agents:
  watcher:
    fake: { read: [] }
`

// watcherMD is an agent that runs on each new version of an item, and on items
// closed within 14 days.
const watcherMD = `---
kind: agent
name: watcher
description: "Watches items."
runtime: claude
tools: Read
source: { connection: fake, kind: item, every: 1m, closed_within: 14d }
triggers:
  changed: old.version != new.version
first_sight: new.version != last_version
result_line: STATUS
ends:
  DONE: {}
---
Look at the item.
`

// harness is an engine on the fake adapter, fakes of the cluster, and a real
// store in a temp dir.
type harness struct {
	t       *testing.T
	ctx     context.Context
	e       *Engine
	st      *store.Store
	src     *fakeSource
	l       *fakeLauncher
	clock   *core.FakeClock
	alerts  *recordSink
	cfg     *config.Config
	dataDir string
	deps    Deps
	ads     *localtest.Adapters
}

// newHarness builds the harness; edit may change the config YAML and the agent
// files before they load.
func newHarness(t *testing.T, edits ...func(cfgYAML *string, files map[string]string)) *harness {
	t.Helper()
	dataDir := t.TempDir()
	cfgYAML := strings.ReplaceAll(testConfigYAML, "DATADIR", dataDir)
	files := map[string]string{agentfile.ClaudeMD: "Shared.", agentfile.ClusterPrompt: "Cluster.", "watcher.md": watcherMD}
	for _, e := range edits {
		e(&cfgYAML, files)
	}
	cfg, err := config.Parse([]byte(cfgYAML))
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
		src: newFakeSource(), l: &fakeLauncher{phase: map[int64]core.JobPhase{}},
		clock: core.NewFakeClock(t0), alerts: &recordSink{},
	}
	// The fake adapter runs as an adapter pod would, its source the harness's.
	h.ads = localtest.New(t, func() *config.Config { return h.cfg }, &loopback.Adapters{
		Infos: []adapter.Info{fakeInfo},
		Open:  func(context.Context, string, adapter.Connection) (any, error) { return h.src, nil },
	}, nil)
	st.Schemas = h.ads.Registry.Schema
	set, err := agentfile.Load(files, h.ads.Registry)
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Problems) > 0 {
		t.Fatalf("agent problems: %v", set.Problems)
	}
	h.deps = Deps{
		Store: st, Launcher: h.l, Agents: &fakeSets{set: set},
		Sources: h.ads.Conns, Registry: h.ads.Registry,
		Config: h.ads.Config,
		Alerts: h.alerts, Pings: &recordSink{}, Clock: h.clock,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	h.e = New(h.deps)
	return h
}

// step runs one engine pass a minute after the last, so every watch is due.
func (h *harness) step() {
	h.t.Helper()
	h.clock.Advance(time.Minute)
	h.e.Step(h.ctx)
}

// runs are the runs on item id, oldest first.
func (h *harness) runs(id string) []*core.Run {
	h.t.Helper()
	rs, err := h.st.SubjectRuns(h.ctx, itemKey(id), "", 100)
	if err != nil {
		h.t.Fatal(err)
	}
	slices.SortFunc(rs, func(a, b *core.Run) int { return int(a.ID - b.ID) })
	return rs
}

// summary is each run on item id as "trigger/status/version".
func (h *harness) summary(id string) []string {
	var out []string
	for _, r := range h.runs(id) {
		out = append(out, fmt.Sprintf("%s/%s/%s", r.Trigger, r.Status, r.Version))
	}
	return out
}

// finish makes the running run on item id end with state, then steps so the
// engine collects it.
func (h *harness) finish(id, state string) {
	h.t.Helper()
	for _, r := range h.runs(id) {
		if r.Status != core.RunRunning {
			continue
		}
		dir := k8s.RunDir(h.dataDir, r.ID)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			h.t.Fatal(err)
		}
		b, _ := json.Marshal(core.RunResult{EndState: state, CostUSD: 0.5})
		if err := os.WriteFile(filepath.Join(dir, core.ResultFile), b, 0o644); err != nil {
			h.t.Fatal(err)
		}
		h.l.phase[r.ID] = core.JobSucceeded
		h.step()
		return
	}
	h.t.Fatalf("no running run on %s: %q", id, h.summary(id))
}

type fakeLauncher struct {
	launched []core.LaunchSpec
	phase    map[int64]core.JobPhase
}

func (l *fakeLauncher) Launch(_ context.Context, spec core.LaunchSpec) error {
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
	l.phase[id] = core.JobFailed
	return nil
}

func (*fakeLauncher) Cleanup(context.Context, core.Run) error { return nil }

func (*fakeLauncher) AgentJobs(context.Context) (map[int64]core.JobPhase, error) { return nil, nil }

func (*fakeLauncher) Reconcile(context.Context, map[int64]core.SubjectKey) error { return nil }

// fakeSets holds one agent set, agents-1.
type fakeSets struct{ set *agentfile.Set }

func (s *fakeSets) Current() (string, *agentfile.Set) { return "agents-1", s.set }

func (s *fakeSets) Lookup(name string) (*agentfile.Set, bool) { return s.set, name == "agents-1" }

func (*fakeSets) Prune(context.Context, int, func(context.Context) (map[string]bool, error)) ([]string, error) {
	return nil, nil
}

type recordSink struct{ sent []core.Alert }

func (r *recordSink) Send(_ context.Context, a core.Alert) error {
	r.sent = append(r.sent, a)
	return nil
}
