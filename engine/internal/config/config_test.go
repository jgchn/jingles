package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/policy"
)

func mustParse(t *testing.T, b []byte) *Config {
	t.Helper()
	cfg, err := parseChecked(t, b)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

const minimal = `
owner: jgchn
llm: { base_url: http://llm }
images: { agent: a, sandbox: s }
connections:
  fake:
    adapter: fake
    scope: [o/r]
    actions:
      pr.read: { read: true }
      pr.comment: {}
    scopes:
      own: {}
`

// chatConn adds a chat connection to minimal's connections.
const chatConn = `  chat-digest:
    adapter: chat
    secrets: { digest: jingles-chat-digest }
    actions:
      chat.post: { webhook: digest }
`

func TestMinimalLoads(t *testing.T) {
	mustParse(t, []byte(minimal))
}

// The agents' settings are free-form, and CEL sees them at the top of config,
// beside the engine's; a string that reads as a duration is one.
func TestAgentSettings(t *testing.T) {
	cfg := mustParse(t, []byte(minimal+`agent_settings:
  ci_rerunner: { max_reruns: 3 }
  issues: { ask_timeout: 3d, repos: { o/r: { skip_labels: [wontfix] } } }
  new_agent: { mode: auto, window: 1h30m, labels: [a, "5m"], nothing: null }
`))
	for key, want := range map[string]any{
		"ci_rerunner.max_reruns": int64(3),
		"issues.ask_timeout":     72 * time.Hour,
		"new_agent.mode":         "auto",
		"new_agent.window":       90 * time.Minute,
		"limits.agent_jobs":      int64(8),
	} {
		if got, ok := cfg.Lookup("fake", key); !ok || got != want {
			t.Errorf("config.%s = %v (%T), want %v", key, got, got, want)
		}
	}
	if got, _ := cfg.Lookup("fake", "new_agent.labels"); len(got.([]any)) != 2 || got.([]any)[1] != 5*time.Minute {
		t.Errorf("config.new_agent.labels = %v", got)
	}
	if _, ok := cfg.Values("fake")["agent_settings"]; ok {
		t.Error("the agents' settings show under agent_settings too")
	}
	if js := cfg.JSONValues("fake")["issues"].(map[string]any); js["ask_timeout"] != float64(72*3600) {
		t.Errorf("a run's context has issues.ask_timeout = %v", js["ask_timeout"])
	}
}

// A chat post names its own target, the webhook, so an agent may be granted it
// off its source's connection with no scope (the digest's grant).
func TestChatGrantOffTheSubjectsConnection(t *testing.T) {
	cfg := mustParse(t, []byte(minimal+chatConn+"agents: { daily-digest: { chat-digest: { act: [chat.post] } } }\n"+
		"alerts: { connection: chat-digest, webhook: digest }\n"))
	if err := cfg.CheckAgent("daily-digest", "", "", ""); err != nil {
		t.Error(err)
	}
	if a := cfg.Actions("chat-digest")["chat.post"]; a.Target != "webhook" || a.Read {
		t.Errorf("chat.post's spec = %+v", a)
	}
	// The adapter parses its actions again when it opens: they go to it as written.
	_, conn, _ := cfg.AdapterConnection("chat-digest")
	if got := string(conn.Actions["chat.post"]); got != `{"webhook":"digest"}` {
		t.Errorf("chat.post as the connection carries it = %s", got)
	}
}

// alerts.webhook and alerts.issue are deprecated spellings of alerts.to.
func TestAlertsAliases(t *testing.T) {
	for _, extra := range []string{
		"alerts: { connection: chat-digest, to: digest }\n",
		"alerts: { connection: chat-digest, webhook: digest }\n",
		"alerts: { connection: chat-digest, issue: digest }\n",
	} {
		cfg := mustParse(t, []byte(minimal+chatConn+extra))
		if a := cfg.Alerts; a.To != "digest" || a.Webhook != "" || a.Issue != "" {
			t.Errorf("%s: alerts = %+v", extra, a)
		}
		if err := cfg.Off("chat-digest"); err != nil {
			t.Errorf("%s: %v", extra, err)
		}
	}
	// A to the adapter refuses is the alerts' problem: the connection stays on.
	raw, err := Parse([]byte(minimal + chatConn + "alerts: { connection: chat-digest, to: team }\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := checked(t, raw)
	if err := cfg.AlertsErr(); err == nil || !strings.Contains(err.Error(), "alerts.to:") || cfg.Off("chat-digest") != nil {
		t.Errorf("alerts err %v, off %v", err, cfg.Off("chat-digest"))
	}
}

func TestInvalidConfigs(t *testing.T) {
	// Each case changes minimal: base replaces it, action and scope add one entry
	// to its actions: or scopes:, and extra is appended.
	tests := []struct {
		name, base, action, scope, extra, want string
	}{
		{name: "empty", base: " ", want: "empty"},
		{name: "unknown top-level key", extra: "chat: { mode: webhook }\n", want: "field chat not found"},
		{name: "unknown nested key", extra: "limits: { trigger: review-requested }\n", want: "field trigger not found"},
		{name: "an agent setting at the top", extra: "fixer: { handle_ci_failures: true }\n", want: "field fixer not found"},
		{name: "an agent setting named as the engine's", extra: "agent_settings: { limits: {} }\n", want: "agent_settings.limits: is an engine setting's name"},
		{name: "an agent setting named scope", extra: "agent_settings: { scope: [] }\n", want: "agent_settings.scope: is an engine setting's name"},
		{name: "no owner", base: strings.Replace(minimal, "owner: jgchn", "", 1), want: "owner: required"},
		{name: "bad timezone", extra: "timezone: Mars/Base\n", want: "timezone"},
		{name: "bad duration", extra: "limits: { stale_after: 2 weeks }\n", want: "invalid duration"},
		{name: "bad quiet hours", extra: "alerts: { quiet_hours: late }\n", want: "alerts.quiet_hours"},
		{name: "alerts on no connection", extra: "alerts: { connection: chime }\n", want: "alerts.connection: no connection chime"},
		{name: "chat alerts to no webhook", base: minimal + chatConn, extra: "alerts: { connection: chat-digest, to: team }\n", want: `alerts.to: want one of the webhooks (digest), got "team"`},
		{name: "alerts without to", base: minimal + chatConn, extra: "alerts: { connection: chat-digest }\n", want: "alerts.to: required"},
		{name: "alerts to without a connection", extra: "alerts: { to: x }\n", want: "alerts.connection: required with to"},
		{name: "alerts on a connection that takes none", extra: "alerts: { connection: fake, to: x }\n", want: "alerts.connection: a fake connection takes no alerts"},
		{name: "alerts webhook and issue", base: minimal + chatConn, extra: "alerts: { connection: chat-digest, webhook: digest, issue: a/b#1 }\n", want: "webhook and issue are both deprecated"},
		{name: "alerts to and webhook", base: minimal + chatConn, extra: "alerts: { connection: chat-digest, to: digest, webhook: digest }\n", want: "to and the deprecated webhook or issue"},
		{name: "deprecated webhook to no webhook", base: minimal + chatConn, extra: "alerts: { connection: chat-digest, webhook: team }\n", want: "alerts.to: want one of the webhooks"},
		// An adapter checks its own actions and scopes; config leads each problem
		// with its path.
		{name: "an action the adapter refuses", action: "pr.x: { rest: [] }", want: `connections.fake.actions.pr.x: json: unknown field "rest"`},
		{name: "a scope the adapter refuses", scope: "s: { allow: 'true' }", want: `connections.fake.scopes.s: json: unknown field "allow"`},
		{name: "an action defined twice", action: "pr.read: {}", want: `"pr.read" is defined twice`},
		{name: "port out of range", extra: "cluster: { host_api_port: 70000 }\n", want: "cluster.host_api_port: must be a port"},
		{name: "port shared", extra: "cluster: { host_api_port: 8082 }\n", want: "cluster.host_api_port: is cluster.api_proxy_port's port too"},
		{name: "missing image", base: strings.Replace(minimal, "sandbox: s", "", 1), want: "images.sandbox: required"},
		{name: "duplicate key", extra: "owner: other\n", want: "already defined"},
		{name: "unknown action", extra: "agents: { a: { fake: { act: [pr.nope] } } }\n", want: `unknown action "pr.nope"`},
		{name: "unknown scope", extra: "agents: { a: { fake: { act: [pr.comment: mine] } } }\n", want: `unknown scope "mine"`},
		{name: "read under act", extra: "agents: { a: { fake: { act: [pr.read] } } }\n", want: "is a read action"},
		{name: "write under read", extra: "agents: { a: { fake: { read: [pr.comment] } } }\n", want: "not a read action"},
		{name: "two actions in one entry", extra: "agents: { a: { fake: { act: [{pr.comment: own, pr.read: own}] } } }\n", want: "exactly one action"},
		{name: "max 0", extra: "agents: { a: { fake: { act: [pr.comment: { max: 0 }] } } }\n", want: "max must be at least 1"},
		{name: "unknown entry key", extra: "agents: { a: { fake: { act: [pr.comment: { limit: 1 }] } } }\n", want: "field limit not found"},
		{name: "bad target", extra: "agents: { a: { fake: { act: [pr.comment: { target: org }] } } }\n", want: "target must be"},
		{name: "granted twice", extra: "agents: { a: { fake: { act: [pr.comment, pr.comment: own] } } }\n", want: "granted twice"},
		{name: "grant scope outside the connection's", extra: "agents: { a: { fake: { scope: [x/y] } } }\n", want: `"x/y" is not in connection fake's scope`},
		{name: "deprecated grant repos outside the connection's scope", extra: "agents: { a: { fake: { repos: [x/y] } } }\n", want: `"x/y" is not in connection fake's scope`},
		{name: "grant scope and repos", extra: "agents: { a: { fake: { scope: [o/r], repos: [o/r] } } }\n", want: "agents.a.fake: scope and the deprecated repos"},
		{name: "scope on an adapter without", base: minimal + strings.Replace(chatConn, "    secrets:", "    scope: [x]\n    secrets:", 1), want: "connections.chat-digest.scope: a chat connection takes none"},
		{name: "connection scope and repos", base: strings.Replace(minimal, "scope: [o/r]", "scope: [o/r]\n    repos: [o/r]", 1), want: "connections.fake: scope and the deprecated repos"},
		{name: "subjects syntax", extra: "agents: { a: { fake: { subjects: 'subject.author ==' } } }\n", want: "agents.a.fake.subjects"},
		{name: "subjects uses request", extra: "agents: { a: { fake: { subjects: 'request.body == null' } } }\n", want: "undeclared reference"},
		{name: "subjects not bool", extra: "agents: { a: { fake: { subjects: '\"x\"' } } }\n", want: "must be a bool"},
		{name: "long_context syntax", extra: "models: { long_context: { a: 'subject.x ==' } }\n", want: "models.long_context.a"},
		{name: "long_context not bool", extra: "models: { long_context: { a: '1' } }\n", want: "must be a bool"},
		{name: "long_context empty", extra: "models: { long_context: { a: '' } }\n", want: "models.long_context.a: empty predicate"},
		{name: "bad agent name", extra: "agents: { Pr_Reviewer: {} }\n", want: "agent names"},
		{name: "scoped read", extra: "agents: { a: { fake: { read: [pr.read: own] } } }\n", want: "reads take no scope"},
	}
	for _, tt := range tests {
		y := minimal
		if tt.base != "" {
			y = tt.base
		}
		if tt.action != "" {
			y = strings.Replace(y, "actions:\n", "actions:\n      "+tt.action+"\n", 1)
		}
		if tt.scope != "" {
			y = strings.Replace(y, "scopes:\n", "scopes:\n      "+tt.scope+"\n", 1)
		}
		_, err := parseChecked(t, []byte(y+tt.extra))
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, err, tt.want)
		}
	}
}

func TestAllErrorsReported(t *testing.T) {
	_, err := parseChecked(t, []byte(minimal+"agents: { a: { fake: { act: [pr.nope, pr.read] } } }\n"))
	if err == nil || !strings.Contains(err.Error(), "pr.nope") || !strings.Contains(err.Error(), "is a read action") {
		t.Errorf("want both errors, got %v", err)
	}
}

func TestWatcher(t *testing.T) {
	// Lay the directory out the way the kubelet does: config.yaml points through
	// ..data, a symlink swapped to a new timestamped directory on each update.
	dir := t.TempDir()
	write := func(version, content string) {
		t.Helper()
		vdir := filepath.Join(dir, version)
		if err := os.Mkdir(vdir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vdir, "config.yaml"), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		tmp := filepath.Join(dir, "..data_tmp")
		if err := os.Symlink(version, tmp); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, filepath.Join(dir, "..data")); err != nil {
			t.Fatal(err)
		}
	}
	write("..v1", minimal)
	path := filepath.Join(dir, "config.yaml")
	if err := os.Symlink("..data/config.yaml", path); err != nil {
		t.Fatal(err)
	}

	w, cfg, err := NewWatcher(path)
	if err != nil || cfg.Owner != "jgchn" {
		t.Fatalf("NewWatcher: %v", err)
	}
	var changes []*Config
	var errs []error
	check := func() {
		w.Check(func(c *Config) { changes = append(changes, c) }, func(e error) { errs = append(errs, e) })
	}

	check() // unchanged
	write("..v2", minimal+"bogus: 1\n")
	check()
	check() // the same bad content alerts once
	write("..v3", strings.Replace(minimal, "owner: jgchn", "owner: other", 1))
	check()

	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "keeping the last good config") {
		t.Errorf("errors = %v", errs)
	}
	if len(changes) != 1 || changes[0].Owner != "other" {
		t.Errorf("changes = %v", changes)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		w.Run(ctx, time.Millisecond, func(*Config) {}, func(error) {})
		close(done)
	}()
	cancel()
	<-done
}

func TestNewWatcherFailsOnBadFirstLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("owner: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := NewWatcher(path); err == nil {
		t.Error("want an error")
	}
	if _, err := Load(filepath.Join(t.TempDir(), "missing.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("Load of a missing file = %v", err)
	}
}

// connectionsExample is the issue's config.yaml example (#44, Part 5) on the fake
// adapter: two connections and grants grouped by them.
const connectionsExample = `
owner: jgchn
llm: { base_url: http://llm }
images: { agent: a, sandbox: s }
connections:
  fake:
    adapter: fake
    secrets: { write: jingles-fake, read: jingles-fake-read }
    repos: [inference-sim/inference-sim, inference-sim/blis]
    settings:
      posting: { default: manual, auto_authors: [jgchn] }
      review: { approve: true, ignore_checks: [codecov/patch] }
    actions:
      pr.read: { read: true, targets: { wide: anywhere } }
      pr.review: {}
      pr.thread.resolve: {}
    scopes:
      own: {}
  fake-jgchn:
    adapter: fake
    secrets: { write: jingles-fake-jgchn }
    scope: [jgchn/jingles]
    actions:
      pr.read: { read: true, targets: { wide: anywhere } }
      issue.create: {}
    scopes:
      filed: { target: wide }
agents:
  pr-reviewer:
    fake:
      subjects: subject.author == me || subject.requested_ever
      read: [pr.read]
      act:
        - pr.review: { max: 1 }
        - pr.thread.resolve: own
  digest:
    fake: { read: [pr.read], target: wide }
    fake-jgchn:
      read: [pr.read: { target: wide }]
      act: [issue.create: filed]
`

// TestConnections covers connections:, grants by connection, and the binding
// rule, at load (Parse) and where an agent file meets config (CheckAgent).
func TestConnections(t *testing.T) {
	type agent struct {
		name, conn string
		kind       core.SubjectKind
	}
	reviewer, digest := agent{"pr-reviewer", "fake", adaptertest.KindItem}, agent{name: "digest"}
	tests := []struct {
		name, old, new string
		agent          agent
		want           string // "" loads
	}{
		{name: "the example loads", agent: reviewer},
		{name: "the digest needs no subject connection", agent: digest},
		{name: "subjects on another kind", agent: agent{"pr-reviewer", "fake", adaptertest.KindNote}, want: "subject has no field requested_ever"},
		{name: "source on an undefined connection", agent: agent{"pr-reviewer", "fake-other", adaptertest.KindItem}, want: "fake-other is not in config.yaml's connections"},
		{name: "grant on an undefined connection", old: "  digest:\n", new: "  digest:\n    gitlab: { read: [pr.read] }\n", want: "agents.digest.gitlab: no connection gitlab"},
		{name: "unknown adapter", old: "adapter: fake\n    secrets: { write: jingles-fake-jgchn }", new: "adapter: gitlab\n    secrets: { write: jingles-fake-jgchn }", want: "a connection of adapter gitlab is named gitlab"},
		{name: "connection not an origin", old: "  fake-jgchn:\n", new: "  fake_jgchn:\n", want: "connections.fake_jgchn: connection names"},
		{name: "connection not named after its adapter", old: "  fake-jgchn:\n", new: "  jgchn:\n", want: "named fake or fake-<suffix>"},
		{name: "a read off the subject's connection without a target", agent: digest,
			old: "fake: { read: [pr.read], target: wide }", new: "fake: { read: [pr.read] }", want: "pr.read is off the subject's connection (none), so it needs a target: wide"},
		{name: "a target the action does not name", agent: digest,
			old: "fake: { read: [pr.read], target: wide }", new: "fake: { read: [pr.read], target: repo }", want: `target must be subject or one of pr.read's targets: wide, got "repo"`},
		{name: "a write off the subject's connection without a scope target", agent: digest,
			old: "filed: { target: wide }", new: "filed: {}", want: "issue.create is off the subject's connection (none), so it needs a scope"},
		{name: "subjects off the source's connection", agent: digest,
			old: "    fake-jgchn:\n", new: "    fake-jgchn:\n      subjects: \"true\"\n", want: "only the source's connection (none) has subjects"},
		{name: "a grant subjects field no kind has", old: "subject.requested_ever", new: "subject.colour", want: "subject has no field colour"},
		{name: "long_context on the source's kind", agent: reviewer,
			old: "agents:\n  pr-reviewer:\n", new: "models: { long_context: { pr-reviewer: subject.requested_ever } }\nagents:\n  pr-reviewer:\n"},
		{name: "a long_context field the source's kind lacks", agent: reviewer,
			old: "agents:\n  pr-reviewer:\n", new: "models: { long_context: { pr-reviewer: subject.colour } }\nagents:\n  pr-reviewer:\n", want: `models.long_context.pr-reviewer: CEL "subject.colour": subject has no field colour`},
	}
	for _, tt := range tests {
		y := connectionsExample
		if tt.old != "" {
			if !strings.Contains(y, tt.old) {
				t.Fatalf("%s: %q is not in the example", tt.name, tt.old)
			}
			y = strings.Replace(y, tt.old, tt.new, 1)
		}
		cfg, err := parseChecked(t, []byte(y))
		if err == nil && tt.agent.name != "" {
			adp := ""
			if tt.agent.conn != "" {
				adp = adaptertest.Name
			}
			err = cfg.CheckAgent(tt.agent.name, tt.agent.conn, adp, tt.agent.kind)
		}
		if tt.want == "" && err != nil {
			t.Errorf("%s: %v", tt.name, err)
		} else if tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, err, tt.want)
		}
	}
	cfg := mustParse(t, []byte(connectionsExample))
	if v, _ := policy.StringList(cfg.Values("fake"), "posting.auto_authors"); len(v) != 1 || v[0] != "jgchn" {
		t.Errorf("config.posting.auto_authors on fake = %v", v)
	}
	if v, _ := cfg.Lookup("fake", "review.approve"); v != true {
		t.Errorf("config.review.approve on fake = %v", v)
	}
	if g := cfg.AdapterGrant("digest", "fake"); len(g.Read) != 1 || g.Read[0].Target != "wide" {
		t.Errorf("a grant's target is its entries' default: %+v", g)
	}
	// The deprecated repos: is the scope.
	if s := cfg.Scope("fake"); len(s) != 2 || cfg.Connections["fake"].Repos != nil {
		t.Errorf("fake's scope = %v", s)
	}
	if v, _ := policy.StringList(cfg.Values("fake"), "scope"); len(v) != 2 {
		t.Errorf("config.scope on fake = %v", v)
	}
}

// likeExample is a second fake organization: fake-org takes fake's actions,
// scopes, settings, and grants, and only pr-reviewer's.
const likeExample = `
owner: jgchn
llm: { base_url: http://llm }
images: { agent: a, sandbox: s }
connections:
  fake:
    adapter: fake
    scope: [inference-sim/blis]
    settings: { review: { approve: true } }
    actions:
      pr.read: { read: true }
      pr.review: {}
  fake-org:
    like: fake
    agents: [pr-reviewer]
    scope: [jgchn/jingles]
agents:
  pr-reviewer:
    fake:
      subjects: subject.requested_ever
      scope: [inference-sim/blis]
      read: [pr.read]
      act: [pr.review]
  pr-fixer:
    fake: { read: [pr.read] }
`

// A connection with like: takes its namesake's actions, scopes, settings, and
// grants (only its agents:'), and its agents watch it as a source.
func TestLikeConnections(t *testing.T) {
	cfg := mustParse(t, []byte(likeExample))
	cn := cfg.Connections["fake-org"]
	if cn.Adapter != "fake" || len(cn.Actions) != 2 {
		t.Errorf("fake-org = adapter %q, actions %v", cn.Adapter, cn.Actions)
	}
	if v, _ := cfg.Lookup("fake-org", "review.approve"); v != true {
		t.Errorf("config.review.approve on fake-org = %v", v)
	}
	g := cfg.Grant("pr-reviewer", "fake-org")
	if g == nil || len(g.Act) != 1 || g.Scope != nil || g.Subjects.Source != "subject.requested_ever" {
		t.Fatalf("pr-reviewer's grant on fake-org = %+v", g)
	}
	if cfg.Grant("pr-reviewer", "fake").Scope == nil {
		t.Error("the copy cleared the original grant's scope")
	}
	if cfg.Grant("pr-fixer", "fake-org") != nil {
		t.Error("pr-fixer, not in agents:, has a grant on fake-org")
	}
	// A listed agent with no grant on fake, as a disabled one, gets none.
	if cfg := mustParse(t, []byte(strings.Replace(likeExample, "agents: [pr-reviewer]", "agents: [pr-reviewer, pr-handoff]", 1))); cfg.Grant("pr-handoff", "fake-org") != nil {
		t.Error("pr-handoff, with no grant on fake, has one on fake-org")
	}
	if got := cfg.SourceConnections("pr-reviewer", "fake"); strings.Join(got, ",") != "fake,fake-org" {
		t.Errorf("pr-reviewer's source connections = %v", got)
	}
	if got := cfg.SourceConnections("pr-fixer", "fake"); strings.Join(got, ",") != "fake" {
		t.Errorf("pr-fixer's source connections = %v", got)
	}
	// Its subjects: is checked on fake-org as the source's, not refused there.
	if err := cfg.CheckAgent("pr-reviewer", "fake", adaptertest.Name, adaptertest.KindItem); err != nil {
		t.Error(err)
	}

	for _, tt := range []struct{ old, new, want string }{
		{"like: fake\n", "like: fake-other\n", "connections.fake-org.like: no connection fake-other"},
		{"like: fake\n", "like: fake-org\n", "cannot be like itself"},
		{"like: fake\n", "like: fake\n    adapter: chat\n", "fake is a fake connection, not chat"},
		{"    scope: [inference-sim/blis]\n    settings", "    agents: [pr-fixer]\n    scope: [inference-sim/blis]\n    settings", "only a connection with like: takes agents:"},
	} {
		y := strings.Replace(likeExample, tt.old, tt.new, 1)
		if y == likeExample {
			t.Fatalf("%q is not in the example", tt.old)
		}
		if _, err := Parse([]byte(y)); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.new, err, tt.want)
		}
	}
}

// commit: wins field by field, then the identity the subject's connection
// reports, then the owner at localhost.
func TestCommitIdentity(t *testing.T) {
	reported := &core.Identity{Name: "bot", Email: "bot@example.com"}
	for _, tc := range []struct {
		commit   Commit
		reported *core.Identity
		want     core.Identity
	}{
		{Commit{}, nil, core.Identity{Name: "jgchn", Email: "jgchn@localhost"}},
		{Commit{}, reported, *reported},
		{Commit{Email: "me@example.com"}, reported, core.Identity{Name: "bot", Email: "me@example.com"}},
		{Commit{Name: "Me", Email: "me@example.com"}, reported, core.Identity{Name: "Me", Email: "me@example.com"}},
	} {
		c := &Config{Owner: "jgchn", Commit: tc.commit}
		if got := c.CommitIdentity(tc.reported); got != tc.want {
			t.Errorf("%+v, %+v: got %+v, want %+v", tc.commit, tc.reported, got, tc.want)
		}
	}
}
