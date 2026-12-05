package config

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter/adaptertest"
	"github.com/jgchn/jingles/engine/internal/core"
)

func mustParse(t *testing.T, b []byte) *Config {
	t.Helper()
	cfg, err := Parse(b)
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
    repos: [o/r]
    actions:
      pr.read: { rest: [{ method: GET, path: "/repos/{repo}/pulls/{number}" }] }
      pr.comment: { rest: [{ method: POST, path: "/repos/{repo}/issues/{number}/comments" }], body_fields: [body] }
    scopes:
      own: { allow: "true" }
`

// slackConn adds a Slack connection to minimal's connections.
const slackConn = `  slack-digest:
    adapter: slack
    secrets: { digest: jingles-slack-digest }
    actions:
      slack.post: { webhook: digest }
`

func TestMinimalLoads(t *testing.T) {
	mustParse(t, []byte(minimal))
}

// A Slack post names its own target, the webhook, so an agent may be granted it
// off its source's connection with no scope (the digest's grant).
func TestSlackGrantOffTheSubjectsConnection(t *testing.T) {
	cfg := mustParse(t, []byte(minimal+slackConn+"agents: { daily-digest: { slack-digest: { act: [slack.post] } } }\n"+
		"alerts: { connection: slack-digest, webhook: digest }\n"))
	if err := cfg.CheckAgent("daily-digest", "", "", ""); err != nil {
		t.Error(err)
	}
	_, conn, _ := cfg.AdapterConnection("slack-digest")
	if hooks := conn.Actions["slack.post"]["webhooks"]; !slices.Equal(hooks.([]string), []string{"digest"}) {
		t.Errorf("slack.post's webhooks = %v", hooks)
	}
}

func TestInvalidConfigs(t *testing.T) {
	// Each case changes minimal: base replaces it, action and scope add one entry
	// to its actions: or scopes:, and extra is appended.
	tests := []struct {
		name, base, action, scope, extra, want string
	}{
		{name: "empty", base: " ", want: "empty"},
		{name: "unknown top-level key", extra: "slack: { mode: webhook }\n", want: "field slack not found"},
		{name: "control issue dropped", extra: "control: { issue: a/b#1 }\n", want: "field control not found"},
		{name: "unknown nested key", extra: "issues: { trigger: review-requested }\n", want: "field trigger not found"},
		{name: "fixer.authors moved to subjects", extra: "fixer: { authors: [jgchn] }\n", want: "field authors not found"},
		{name: "no owner", base: strings.Replace(minimal, "owner: jgchn", "", 1), want: "owner: required"},
		{name: "bad timezone", extra: "timezone: Mars/Base\n", want: "timezone"},
		{name: "bad duration", extra: "limits: { stale_after: 2 weeks }\n", want: "invalid duration"},
		{name: "bad quiet hours", extra: "alerts: { quiet_hours: late }\n", want: "alerts.quiet_hours"},
		{name: "alerts on no connection", extra: "alerts: { connection: chime }\n", want: "alerts.connection: no connection chime"},
		{name: "slack alerts to no webhook", base: minimal + slackConn, extra: "alerts: { connection: slack-digest, webhook: team }\n", want: "alerts.webhook"},
		{name: "slack post to an unknown webhook", base: strings.Replace(minimal+slackConn, "webhook: digest", "webhook: [digest, team]", 1), want: `webhook "team" is not one of the connection's secrets`},
		{name: "slack action unknown", base: minimal + slackConn + "      slack.dm: {}\n", want: "only action is slack.post"},
		{name: "routes on a slack action", base: strings.Replace(minimal+slackConn, "webhook: digest", "builtin: push", 1), want: "takes only the adapter's settings"},
		{name: "unknown action field", action: "pr.x: { builtin: push, webhook: a }", want: "unknown field webhook"},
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
		{name: "repo not watched", extra: "agents: { a: { fake: { repos: [x/y] } } }\n", want: "not a repo of connection fake"},
		{name: "subjects syntax", extra: "agents: { a: { fake: { subjects: 'subject.author ==' } } }\n", want: "agents.a.fake.subjects"},
		{name: "subjects uses request", extra: "agents: { a: { fake: { subjects: 'request.body == null' } } }\n", want: "undeclared reference"},
		{name: "subjects not bool", extra: "agents: { a: { fake: { subjects: '\"x\"' } } }\n", want: "must be a bool"},
		{name: "bad agent name", extra: "agents: { Pr_Reviewer: {} }\n", want: "agent names"},
		{name: "action without routes", action: "issue.close: {}", want: "needs rest, graphql, or builtin"},
		{name: "bad method", action: "pr.x: { rest: [{ method: FETCH, path: /a }] }", want: "method"},
		{name: "bad path", action: "pr.x: { rest: [{ method: POST, path: a }] }", want: "must start with /"},
		{name: "when compile error", action: "pr.x: { rest: [{ method: POST, path: /a, when: 'request.body.event ==' }] }", want: "actions.pr.x.rest[0].when"},
		{name: "graphql needs one field", action: "pr.x: { graphql: [{ mutation: a, query: b }] }", want: "exactly one of mutation or query"},
		{name: "bad node type", action: "pr.x: { graphql: [{ mutation: a, node: { id: thread } }] }", want: "TypeName"},
		{name: "unknown builtin", action: "pr.x: { builtin: merge }", want: "unknown built-in"},
		{name: "public write", action: "pr.x: { token: public, rest: [{ method: POST, path: '/repos/{repo}/x' }] }", want: "only REST reads"},
		{name: "public GraphQL read", action: "pr.x: { token: public, graphql: [{ query: node }] }", want: "only REST reads"},
		{name: "public read with no repo", action: "pr.x: { token: public, rest: [{ method: GET, path: /search/issues }] }", want: "names its repo"},
		{name: "write token named", action: "pr.x: { token: write, rest: [{ method: GET, path: '/repos/{repo}' }] }", want: "only token"},
		{name: "scoped read", extra: "agents: { a: { fake: { read: [pr.read: own] } } }\n", want: "reads take no scope"},
		{name: "bad action name", action: "comment: { builtin: push }", want: "resource.action"},
		{name: "redirects on a write", action: "pr.x: { rest: [{ method: POST, path: /a }], redirect_hosts: [h] }", want: "only read actions"},
		{name: "no allow or verify", scope: "s: { fetch: { a: { snapshot: ci } } }", want: "needs allow or verify"},
		{name: "allow compile error", scope: "s: { allow: 'request.body.x &&' }", want: "scopes.s.allow"},
		{name: "let before its dependency", scope: "s: { let: { b: 'a + 1', a: '1' }, allow: 'b > 1' }", want: "undeclared reference to 'a'"},
		{name: "let shadows a variable", scope: "s: { let: { request: '1' }, allow: 'true' }", want: "cannot be a variable name"},
		{name: "fetch uses a later fetch", scope: "s: { fetch: { x: { rest: 'GET /a/{y.id}' }, y: { snapshot: ci } }, allow: 'true' }", want: "undeclared reference to 'y'"},
		{name: "fetch with two kinds", scope: "s: { fetch: { x: { rest: 'GET /a', snapshot: ci } }, allow: 'true' }", want: "exactly one of"},
		{name: "rest not GET", scope: "s: { fetch: { x: { rest: 'POST /a' } }, allow: 'true' }", want: "GET /path"},
		{name: "bad snapshot", scope: "s: { fetch: { x: { snapshot: pr } }, allow: 'true' }", want: "must be ci or subject"},
		{name: "ignore_checks not a list", scope: "s: { fetch: { x: { snapshot: ci, ignore_checks: review.approve } }, allow: 'true' }", want: "not a list"},
		{name: "ignore_checks missing", scope: "s: { fetch: { x: { snapshot: ci, ignore_checks: review.nope } }, allow: 'true' }", want: "not a list"},
		{name: "graphql paginate true", scope: "s: { fetch: { x: { graphql: 'query{a}', paginate: true } }, allow: 'true' }", want: "lists the connections"},
		{name: "retry times", scope: "s: { fetch: { x: { graphql: 'query{a}', retry_while: { expr: 'x.a', times: 50, every: 1s } } }, allow: 'true' }", want: "1 to 10"},
		{name: "retry expr compile", scope: "s: { fetch: { x: { graphql: 'query{a}', retry_while: { expr: 'x.a ==', times: 1, every: 1s } } }, allow: 'true' }", want: "retry_while.expr"},
		{name: "audit unknown action", scope: "s: { fetch: { x: { audit: { agent: run.agent, action: pr.nope } } }, allow: 'true' }", want: "unknown action"},
		{name: "verify image unknown", scope: "s: { verify: { image: gpu, script: 'true' } }", want: "not a key of images"},
		{name: "bad input shape", scope: "s: { inputs: { base: path }, verify: { image: sandbox, script: 'true' } }", want: "shape must be"},
		{name: "judge without allow", scope: "s: { judge: { criteria: c.md, input: '[]' }, verify: { image: sandbox, script: 'true' } }", want: "judge only narrows allow"},
		{name: "judge criteria path", scope: "s: { allow: 'true', judge: { criteria: ../x.md, input: '[]' } }", want: "criteria file name"},
		{name: "unknown scope key", scope: "s: { allow: 'true', deny: 'false' }", want: "field deny not found"},
		{name: "bad scope name", scope: "Own: { allow: 'true' }", want: "scope names"},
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
		_, err := Parse([]byte(y + tt.extra))
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, err, tt.want)
		}
	}
}

func TestAllErrorsReported(t *testing.T) {
	_, err := Parse([]byte(minimal + "agents: { a: { fake: { act: [pr.nope, pr.read] } } }\n"))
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
      pr.read: { rest: [{ method: GET, path: "/repos/{repo}/pulls/{number}" }] }
      pr.review: { rest: [{ method: POST, path: "/repos/{repo}/pulls/{number}/reviews" }], builtin: review-delivery }
      pr.thread.resolve: { graphql: [{ mutation: resolveReviewThread }] }
    scopes:
      own: { allow: "true" }
  fake-jgchn:
    adapter: fake
    secrets: { write: jingles-fake-jgchn }
    repos: [jgchn/jingles]
    actions:
      pr.read: { rest: [{ method: GET, path: "/repos/{repo}/pulls/{number}" }] }
      issue.create: { rest: [{ method: POST, path: "/repos/{repo}/issues" }] }
    scopes:
      filed: { allow: "true", target: repo }
agents:
  pr-reviewer:
    fake:
      subjects: subject.author == me || subject.requested_ever
      read: [pr.read]
      act:
        - pr.review: { max: 1 }
        - pr.thread.resolve: own
  digest:
    fake: { read: [pr.read], target: repo }
    fake-jgchn:
      read: [pr.read: { target: repo }]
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
		{name: "unknown adapter", old: "adapter: fake\n    secrets: { write: jingles-fake-jgchn }", new: "adapter: gitlab\n    secrets: { write: jingles-fake-jgchn }", want: `unknown adapter "gitlab"`},
		{name: "connection not an origin", old: "  fake-jgchn:\n", new: "  fake_jgchn:\n", want: "connections.fake_jgchn: connection names"},
		{name: "connection not named after its adapter", old: "  fake-jgchn:\n", new: "  jgchn:\n", want: "named fake or fake-<suffix>"},
		{name: "a read off the subject's connection without a target", agent: digest,
			old: "fake: { read: [pr.read], target: repo }", new: "fake: { read: [pr.read] }", want: "pr.read is off the subject's connection (none), so it needs target: repo"},
		{name: "a write off the subject's connection without a scope target", agent: digest,
			old: "filed: { allow: \"true\", target: repo }", new: "filed: { allow: \"true\" }", want: "issue.create is off the subject's connection (none), so it needs a scope"},
		{name: "subjects off the source's connection", agent: digest,
			old: "    fake-jgchn:\n", new: "    fake-jgchn:\n      subjects: \"true\"\n", want: "only the source's connection (none) has subjects"},
		{name: "a grant subjects field no kind has", old: "subject.requested_ever", new: "subject.colour", want: "subject has no field colour"},
	}
	for _, tt := range tests {
		y := connectionsExample
		if tt.old != "" {
			if !strings.Contains(y, tt.old) {
				t.Fatalf("%s: %q is not in the example", tt.name, tt.old)
			}
			y = strings.Replace(y, tt.old, tt.new, 1)
		}
		cfg, err := Parse([]byte(y))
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
	if v, _ := cfg.StringList("fake", "posting.auto_authors"); len(v) != 1 || v[0] != "jgchn" {
		t.Errorf("config.posting.auto_authors on fake = %v", v)
	}
	if v, _ := cfg.Lookup("fake", "review.approve"); v != true {
		t.Errorf("config.review.approve on fake = %v", v)
	}
	if g := cfg.AdapterGrant("digest", "fake"); len(g.Read) != 1 || g.Read[0].Target != TargetRepo {
		t.Errorf("a grant's target is its entries' default: %+v", g)
	}
}
