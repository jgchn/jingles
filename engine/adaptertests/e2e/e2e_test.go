// Package e2e runs the real engine, api-proxy and its built-ins, store, config
// from the shipped grants, agent files from config/agents, and the in-pod runner
// (jingles-agent-run's logic, with the GitHub adapter's real tools,
// jingles-gh, jingles-gh-get, jingles-git, and jingles-push) together in one process. Only GitHub
// (githubtest's fake, over a bare git repo), the Job launcher (it runs the pod's
// runner in process), the LLM, and claude (a shell script that runs a plan of
// helper calls) are fakes. It has no code of its own, only tests.
package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/adapters/github/githubtest"
	"github.com/jgchn/jingles/adapters/github/mirror"
	"github.com/jgchn/jingles/adapters/github/push"
	"github.com/jgchn/jingles/adapters/github/review"
	"github.com/jgchn/jingles/adapters/github/wire"
	"github.com/jgchn/jingles/adapters/slack/slack"
	"github.com/jgchn/jingles/engine/adaptertests/all"
	"github.com/jgchn/jingles/engine/adaptertests/shipped"
	"github.com/jgchn/jingles/engine/internal/adapter/localtest"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/alert"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/engine"
	"github.com/jgchn/jingles/engine/internal/host"
	"github.com/jgchn/jingles/engine/internal/k8s"
	"github.com/jgchn/jingles/engine/internal/proxy"
	"github.com/jgchn/jingles/engine/internal/runner"
	"github.com/jgchn/jingles/engine/internal/store"
)

const (
	owner     = "jgchn"
	repo      = "inference-sim/inference-sim"
	alertRepo = "jgchn/jingles"
)

var (
	agentsDir = filepath.Join("..", "..", "..", "config", "agents")
	binDir    string // the helpers, built once, and the fake claude
)

// claudeScript is the fake claude: it runs the next plan the test wrote for the
// agent (a shell snippet of helper calls) and prints its result line as claude's
// stream-json result event. With no plan, it ends with the agent's default.
const claudeScript = `#!/bin/sh
agent=$4
dir="$E2E_PLANS/$agent"
mkdir -p "$dir"
n=$(( $(cat "$dir/count" 2>/dev/null || echo 0) + 1 ))
echo "$n" >"$dir/count"
line=$(cat "$dir/default")
if [ -f "$dir/$n.sh" ]; then
  if ! . "$dir/$n.sh" >"$dir/$n.log" 2>&1; then
    echo "plan $n of $agent failed:" >&2; cat "$dir/$n.log" >&2; exit 1
  fi
  line=$(cat "$dir/$n.result")
fi
printf '{"type":"result","result":"%s","total_cost_usd":0.25}\n' "$line"
`

func TestMain(m *testing.M) {
	os.Exit(func() int {
		dir, err := os.MkdirTemp("", "jingles-e2e-bin")
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		defer os.RemoveAll(dir)
		// The GitHub adapter's tools, as its pod builds them from its Info.
		args := []string{"build", "-o", dir + string(os.PathSeparator)}
		for _, tool := range ghadapter.Tools {
			args = append(args, tool.Package)
		}
		build := exec.Command("go", args...)
		build.Dir = filepath.Join("..", "..", "..", "adapters", "github")
		if out, err := build.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "building the helpers: %v\n%s", err, out)
			return 1
		}
		if err := os.WriteFile(filepath.Join(dir, "claude"), []byte(claudeScript), 0o755); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		binDir = dir
		// Absolute: runs start in their own dirs.
		if agentsDir, err = filepath.Abs(agentsDir); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return m.Run()
	}())
}

// clusterYAML is the cluster's half of config.yaml; the shipped grants are
// merged into it, as deploy does.
const clusterYAML = `
owner: jgchn
connections:
  github:
    adapter: github
    scope: [inference-sim/inference-sim]
    settings: { posting: { default: auto }, review: { include_team_requests: false, approve: true } }
  github-alerts:
    adapter: github
    secrets: { write: jingles-github-alerts }
    scope: [jgchn/jingles]
llm: { base_url: "http://litellm.invalid" }
images: { agent: agent-img, sandbox: sandbox-img }
alerts: { connection: github-alerts, to: "jgchn/jingles#1", quiet_hours: "" }
cluster: { data_dir: DATADIR }
# Deploy ships auto; suggest lets the CI approver's ping show what it decided.
agent_settings: { ci_approver: { mode: suggest } }
`

// t0 is 10:00 in New York.
var t0 = time.Date(2026, 12, 4, 15, 0, 0, 0, time.UTC)

type world struct {
	t       *testing.T
	ctx     context.Context
	clock   *core.FakeClock
	dataDir string
	plans   string
	work    string // a clone of the repo, for setting up branches
	gh      *githubtest.Fake
	st      *store.Store
	cfg     *config.Config
	ads     *localtest.Adapters // the connections, which check cfg
	set     *agentfile.Set
	eng     *engine.Engine
	l       *launcher
	digests digestPosts // what daily-digest posted to slack-digest
}

func newWorld(t *testing.T) *world {
	t.Helper()
	for _, tool := range []string{"git", "python3", "sh"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	root := t.TempDir()
	w := &world{t: t, ctx: context.Background(), clock: core.NewFakeClock(t0),
		dataDir: filepath.Join(root, "data"), plans: filepath.Join(root, "plans"), work: filepath.Join(root, "work")}

	os.MkdirAll(w.dataDir, 0o755)

	// The repo's code: main and a bare "GitHub" remote.
	remotes := filepath.Join(root, "remotes")
	bare := filepath.Join(remotes, repo+".git")
	os.MkdirAll(bare, 0o755)
	git(t, bare, "init", "-q", "--bare", "-b", "main")
	git(t, root, "clone", "-q", bare, w.work)
	w.commit(map[string]string{"README.md": "# sim\n", "route.go": "package sim\n\nfunc Route(n int) int { return n }\n"}, "Add the router")
	git(t, w.work, "push", "-q", "origin", "main")
	w.gh = githubtest.New(githubtest.Options{Repo: repo, Owner: owner, Remotes: remotes, Now: w.clock.Now})
	srv := httptest.NewServer(w.gh)
	t.Cleanup(srv.Close)

	// Config, as deploy renders it.
	cfgYAML := shipped.Config(t, strings.ReplaceAll(clusterYAML, "DATADIR", w.dataDir))
	cfgPath := filepath.Join(root, "config.yaml")
	if err := os.WriteFile(cfgPath, cfgYAML, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	w.cfg = cfg

	st, err := store.Open(w.ctx, filepath.Join(w.dataDir, "jingles.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	w.st = st
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	conf := func() *config.Config { return w.ads.Config() }

	gh, err := ghclient.New(ghclient.Options{Owner: owner, BaseURL: srv.URL, Clock: w.clock,
		Tokens: ghclient.Tokens{Write: "write-token", Read: "read-token"},
		Sleep:  func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	// The alerts connection has its own token, as deploy's github-alerts does.
	alertsGH, err := ghclient.New(ghclient.Options{Owner: owner, Origin: "github-alerts", BaseURL: srv.URL, Tokens: ghclient.Tokens{Write: "alerts-token"}})
	if err != nil {
		t.Fatal(err)
	}
	agentSets := func(string) (*agentfile.Set, error) { return w.set, nil }
	// The adapters report what they read once w.ads starts them.
	reads := func(conn string) []string { return host.RegistryReads(w.ads.Registry, conf)(conn) }
	hosts := host.New(host.Deps{Store: st, Config: conf, Judge: fakeLLM{}, AgentSets: agentSets, DataDir: w.dataDir, Reads: reads})
	mirrors := &mirror.Mirrors{DataDir: host.DataDir(w.dataDir, "github"), Remote: "file://" + remotes}
	gd := ghadapter.Deps{Mirrors: mirrors, Clock: w.clock}
	reviews := func(c adapter.Connection) *review.Delivery {
		return &review.Delivery{Host: c.Host, GitHub: gh, Clock: w.clock, Log: log}
	}
	pusher := func(c adapter.Connection) *push.Pusher {
		return &push.Pusher{Host: c.Host, GitHub: gh, Mirrors: mirrors, RunsDir: c.RunsDir, Token: "write-token", BranchPattern: wire.IssueBranch}
	}
	// Each connection's adapter runs as its pod would. It works through the
	// test's client, which has the fake's tokens, and shares it with its API
	// as the adapter does.
	w.ads = localtest.New(t, func() *config.Config { return w.cfg }, &loopback.Adapters{
		Infos: all.Infos,
		Host:  func(conn string) adapter.Host { return hosts.For(conn) },
		Open: func(_ context.Context, _ string, c adapter.Connection) (any, error) {
			if c.Name == "slack-digest" {
				c.Secrets = map[string][]byte{"digest": []byte(slack.WebhookPrefix + "services/test")}
				return slack.Open(c, &http.Client{Transport: &w.digests})
			}
			if c.Name == "github-alerts" {
				return ghadapter.New(c, alertsGH, ghadapter.Deps{Clock: w.clock})
			}
			rd := reviews(c)
			d := gd
			d.Reviews = func(ghadapter.API) adapter.Upkeep { return rd }
			conn, err := ghadapter.New(c, gh, d)
			if err != nil {
				return nil, err
			}
			set, err := ghadapter.SettingsOf(c)
			if err != nil {
				return nil, err
			}
			return ghapi.NewConn(conn, c, ghapi.Deps{
				GitHub: gh, Snapshots: &ghapi.StoredSnapshots{Host: c.Host, GitHub: gh, IncludeTeams: set.Review.IncludeTeamRequests},
				Reviews: rd, Pusher: pusher(c), Mirrors: mirrors, Clock: w.clock, Log: log,
			})
		},
	}, hosts.Connection)
	st.Schemas = w.ads.Registry.Schema
	set, err := agentfile.LoadDir(agentsDir, w.ads.Registry)
	if err != nil || len(set.Problems) > 0 {
		t.Fatalf("agents: %v %v", err, set.Problems)
	}
	w.set = set
	conns := w.ads.Conns
	sink := &alert.Sink{Config: conf, Notifier: conns.Notifier, Log: log}
	px := proxy.New(proxy.Deps{
		Store: st, Config: conf, AgentSets: agentSets, Clock: w.clock, Log: log,
		API: func(ctx context.Context, conn string) (adapter.API, error) {
			h, err := conns.Handle(ctx, conn)
			if err != nil {
				return nil, err
			}
			api, _ := adapter.As[adapter.API](h)
			return api, nil
		},
	})
	proxySrv := httptest.NewServer(px)
	t.Cleanup(proxySrv.Close)

	w.l = &launcher{w: w, phase: map[int64]core.JobPhase{}, proxyURL: proxySrv.URL, cfgPath: cfgPath}
	w.eng = engine.New(engine.Deps{
		Store: st, Launcher: w.l, Agents: sets{w}, Config: conf,
		Sources: conns, Registry: w.ads.Registry,
		Gate: fakeLLM{}, ReconcileProxy: px.Reconcile,
		Alerts: sink, Pings: sink, Clock: w.clock, Log: log,
	})
	if err := w.eng.Start(w.ctx); err != nil {
		t.Fatal(err)
	}
	for agent, line := range map[string]string{"pr-reviewer": "VERDICT: CLOSED", "pr-fixer": "STATUS: DONE",
		"issue-reviewer": "VERDICT: NOTHING (nothing to do)", "issue-implementer": "STATUS: DONE"} {
		w.writePlanFile(agent, "default", line)
	}
	return w
}

// digestPosts is the digest's Slack webhook: it keeps each message's text.
type digestPosts struct {
	mu    sync.Mutex
	texts []string
}

func (d *digestPosts) RoundTrip(r *http.Request) (*http.Response, error) {
	var msg struct{ Text string }
	_ = json.NewDecoder(r.Body).Decode(&msg)
	d.mu.Lock()
	d.texts = append(d.texts, msg.Text)
	d.mu.Unlock()
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Header: http.Header{}, Request: r}, nil
}

// commit commits files on the work clone's current branch.
func (w *world) commit(files map[string]string, msg string) string {
	w.t.Helper()
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(w.work, name), []byte(text), 0o644); err != nil {
			w.t.Fatal(err)
		}
	}
	git(w.t, w.work, "add", "-A")
	git(w.t, w.work, "commit", "-q", "-m", msg)
	return git(w.t, w.work, "rev-parse", "HEAD")
}

// branch pushes a branch off main with files committed on it.
func (w *world) branch(name string, files map[string]string) {
	w.t.Helper()
	git(w.t, w.work, "checkout", "-q", "-b", name, "main")
	w.commit(files, "Change "+name)
	git(w.t, w.work, "push", "-q", "origin", name)
	git(w.t, w.work, "checkout", "-q", "main")
}

// plan is what the fake claude does on the agent's next run: shell lines, with
// the files they read, and the result line it ends with.
type plan struct {
	sh     string
	files  map[string]any // name to JSON body, in the plan dir as $P/<name>
	result string
}

func (w *world) writePlanFile(agent, name string, v any) {
	w.t.Helper()
	dir := filepath.Join(w.plans, agent)
	os.MkdirAll(dir, 0o755)
	var b []byte
	if s, ok := v.(string); ok {
		b = []byte(s)
	} else {
		b, _ = json.Marshal(v)
	}
	if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// expect queues p as the agent's nth run (from 1).
func (w *world) expect(agent string, n int, p plan) {
	w.t.Helper()
	for name, v := range p.files {
		w.writePlanFile(agent, name, v)
	}
	// The files go into the run dir, where an agent writes them: jingles-gh reads
	// files only there and in the worktree.
	w.writePlanFile(agent, fmt.Sprintf("%d.sh", n), "set -e\nP=\"$JINGLES_RUN_DIR\"\n"+
		"cp "+filepath.Join(w.plans, agent)+"/*.json \"$P\"/ 2>/dev/null || true\n"+p.sh)
	w.writePlanFile(agent, fmt.Sprintf("%d.result", n), p.result)
}

// step is one engine pass, a minute after the last. Launches run their pod's
// runner to the end, so one pass starts, and the next collects, a run.
func (w *world) step() {
	w.t.Helper()
	w.clock.Advance(time.Minute)
	w.eng.Step(w.ctx)
}

// runs is the subject's runs, oldest first, as "agent/trigger/status/end".
func (w *world) runs(n int) []string {
	w.t.Helper()
	// GitHub numbers PRs and issues from one sequence, so only one kind has runs.
	rs, err := w.st.SubjectRuns(w.ctx, ghclient.Key("github", ghcore.KindPR, repo, n), "", 100)
	if err != nil {
		w.t.Fatal(err)
	}
	issueRuns, err := w.st.SubjectRuns(w.ctx, ghclient.Key("github", ghcore.KindIssue, repo, n), "", 100)
	if err != nil {
		w.t.Fatal(err)
	}
	rs = append(rs, issueRuns...)
	var out []string
	for i := len(rs) - 1; i >= 0; i-- {
		r := rs[i]
		s := fmt.Sprintf("%s/%s/%s/%s", r.Agent, r.Trigger, r.Status, r.EndState)
		if r.Error != "" {
			s += " (" + r.Error + ")"
		}
		out = append(out, s)
	}
	return out
}

func (w *world) wantRuns(n int, want ...string) {
	w.t.Helper()
	if got := w.runs(n); !slices.Equal(got, want) {
		w.t.Fatalf("runs on #%d:\n  got  %q\n  want %q\n%s", n, got, want, w.logs())
	}
}

// logs are the fake claude's plan logs and the runs' transcripts, for failures.
func (w *world) logs() string {
	var b strings.Builder
	files, _ := filepath.Glob(filepath.Join(w.plans, "*", "*.log"))
	runs, _ := filepath.Glob(filepath.Join(w.dataDir, "runs", "*", core.TranscriptFile))
	for _, f := range append(files, runs...) {
		c, _ := os.ReadFile(f)
		fmt.Fprintf(&b, "--- %s\n%s\n", f, c)
	}
	return b.String()
}

// audit is the agent's writes on a subject through api-proxy, oldest first, as
// "action/outcome": every action that is not a read, state writes included, and
// any refused call.
func (w *world) audit(n int, agent string) []string {
	w.t.Helper()
	es, err := w.st.SubjectAudit(w.ctx, ghclient.Key("github", ghcore.KindPR, repo, n), agent, "")
	if err != nil {
		w.t.Fatal(err)
	}
	issueEs, err := w.st.SubjectAudit(w.ctx, ghclient.Key("github", ghcore.KindIssue, repo, n), agent, "")
	if err != nil {
		w.t.Fatal(err)
	}
	es = append(es, issueEs...)
	var out []string
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		read := w.ads.Config().Actions("github")[e.Action].Read || e.Action == proxy.ActionStateRead
		if !read || e.Outcome == core.AuditRefused {
			out = append(out, e.Action+"/"+string(e.Outcome))
		}
	}
	return out
}

// launcher runs a launched pod's jingles-agent-run in process, to its end.
type launcher struct {
	w        *world
	mu       sync.Mutex
	phase    map[int64]core.JobPhase
	proxyURL string
	cfgPath  string
}

func (l *launcher) Launch(ctx context.Context, spec core.LaunchSpec) error {
	w := l.w
	id := spec.Run.ID
	dir := k8s.RunDir(w.dataDir, id)
	home := filepath.Join(w.t.TempDir(), "home")
	os.MkdirAll(home, 0o755)
	tokenFile := filepath.Join(home, "token")
	if err := os.WriteFile(tokenFile, []byte(spec.Token), 0o400); err != nil {
		return err
	}
	// A write checkout commits as the GitHub connection reports its owner.
	if want := w.cfg.Owner + "@users.noreply.github.com"; spec.Checkout == core.CheckoutWrite && spec.Env[core.EnvCommitEmail] != want {
		return fmt.Errorf("commit email %q, want %q", spec.Env[core.EnvCommitEmail], want)
	}
	ar := &runner.AgentRun{
		Config: w.cfg, ContextFile: filepath.Join(dir, core.RunContextFile), RunDir: dir, AgentsDir: agentsDir,
		// What the GitHub adapter's Workspace gave the run, as the pod gets it.
		WorktreeDir: spec.Env[core.EnvWorktree], Mirror: spec.Env[core.EnvCheckoutSource], CheckoutRef: spec.Env[core.EnvCheckoutRef],
		Identity: core.Identity{Name: spec.Env[core.EnvCommitName], Email: spec.Env[core.EnvCommitEmail]},
		Model:    spec.Model, Home: home, Tools: runTools(spec.Tools),
		TokenFile: tokenFile, ProxyURL: l.proxyURL, Claude: filepath.Join(binDir, "claude"), Timeout: 2 * time.Minute,
		BaseEnv: []string{
			"PATH=" + binDir + string(os.PathListSeparator) + os.Getenv("PATH"),
			"JINGLES_CONFIG=" + l.cfgPath, "E2E_PLANS=" + w.plans,
			core.EnvAgentsDir + "=" + agentsDir, "GIT_CONFIG_GLOBAL=/dev/null",
		},
	}
	b, err := os.ReadFile(ar.ContextFile)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, &ar.Context); err != nil {
		return err
	}
	res := ar.Run(ctx)
	if err := runner.WriteResult(dir, res); err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.phase[id] = core.JobSucceeded
	if res.Error != "" {
		l.phase[id] = core.JobFailed
	}
	return nil
}

// runTools are the tools the engine chose for a run, as the launcher passes
// them in core.EnvTools; all of them are in binDir.
func runTools(mounts []core.ToolMount) []core.RunTool {
	var out []core.RunTool
	for _, m := range mounts {
		out = append(out, m.Tools...)
	}
	return out
}

func (l *launcher) Phase(_ context.Context, id int64) (core.JobPhase, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if p, ok := l.phase[id]; ok {
		return p, nil
	}
	return core.JobMissing, nil
}

func (l *launcher) Cancel(context.Context, int64) error     { return nil }
func (l *launcher) Cleanup(context.Context, core.Run) error { return nil }
func (l *launcher) AgentJobs(context.Context) (map[int64]core.JobPhase, error) {
	return map[int64]core.JobPhase{}, nil
}
func (l *launcher) Reconcile(context.Context, map[int64]core.SubjectKey) error { return nil }

// sets is the agents ConfigMap: config/agents as shipped.
type sets struct{ w *world }

func (s sets) Current() (string, *agentfile.Set) { return "jingles-agents-e2e", s.w.set }
func (s sets) Lookup(string) (*agentfile.Set, bool) {
	return s.w.set, true
}
func (s sets) Prune(context.Context, int, func(context.Context) (map[string]bool, error)) ([]string, error) {
	return nil, nil
}

// fakeLLM is the gate and the judge: no scenario here needs either, so any call
// is a failure the test sees as a refusal.
type fakeLLM struct{}

func (fakeLLM) Gate(context.Context, string, map[string]any) (bool, error) {
	return false, fmt.Errorf("no LLM in the e2e test")
}
func (fakeLLM) Judge(context.Context, string, []string) (bool, error) {
	return false, fmt.Errorf("no LLM in the e2e test")
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=alice", "GIT_AUTHOR_EMAIL=alice@example.com",
		"GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}
