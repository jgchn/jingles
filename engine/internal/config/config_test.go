package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/internal/core"
)

// docConfig is base.yaml with the design doc's examples merged in, keeping key
// order (lets and fetches depend on it).
func docConfig(t *testing.T) []byte {
	t.Helper()
	var root yaml.Node
	for _, f := range []string{"base.yaml", "doc-grants.yaml", "doc-actions-scopes.yaml", "doc-verify-consented.yaml"} {
		b, err := os.ReadFile(filepath.Join("testdata", f))
		if err != nil {
			t.Fatal(err)
		}
		var n yaml.Node
		if err := yaml.Unmarshal(b, &n); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if root.Kind == 0 {
			root = n
			continue
		}
		mergeMappings(root.Content[0], n.Content[0])
	}
	b, err := yaml.Marshal(&root)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mergeMappings(dst, src *yaml.Node) {
	for i := 0; i < len(src.Content); i += 2 {
		k, v := src.Content[i], src.Content[i+1]
		merged := false
		for j := 0; j < len(dst.Content); j += 2 {
			if dst.Content[j].Value == k.Value && dst.Content[j+1].Kind == yaml.MappingNode && v.Kind == yaml.MappingNode {
				mergeMappings(dst.Content[j+1], v)
				merged = true
			}
		}
		if !merged {
			dst.Content = append(dst.Content, k, v)
		}
	}
}

func mustParse(t *testing.T, b []byte) *Config {
	t.Helper()
	cfg, err := Parse(b)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return cfg
}

func TestDesignDocExamplesLoad(t *testing.T) {
	cfg := mustParse(t, docConfig(t))

	r := cfg.Grant("pr-reviewer", "github")
	if r == nil || r.Subjects.Program() == nil {
		t.Fatal("pr-reviewer grant missing or its subjects not compiled")
	}
	want := []GrantEntry{
		{Action: "pr.review", Max: 1},
		{Action: "pr.thread.resolve", Scope: "own"},
		{Action: "pr.reaction.add", Scope: "reactable"},
		{Action: "pr.approve", Scope: "when-green", Max: 1},
		{Action: "pr.review.dismiss", Scope: "own-approval"},
	}
	if len(r.Act) != len(want) {
		t.Fatalf("act = %+v", r.Act)
	}
	for i := range want {
		if r.Act[i] != want[i] {
			t.Errorf("act[%d] = %+v, want %+v", i, r.Act[i], want[i])
		}
	}
	if f := cfg.Grant("pr-fixer", "github"); f.Act[0] != (GrantEntry{Action: "pr.push"}) || f.Act[3] != (GrantEntry{Action: "actions.rerun", Scope: "once", Max: 1}) {
		t.Errorf("pr-fixer act = %+v", f.Act)
	}
	if got := cfg.CallLimit(GrantEntry{Action: "pr.comment.reply"}); got != 20 {
		t.Errorf("default call limit = %d", got)
	}

	approve := cfg.Actions("github")["pr.approve"]
	if len(approve.REST) != 1 || approve.REST[0].Require[0] != "commit_id" || len(approve.GraphQL) != 0 || len(approve.BodyFields) != 2 {
		t.Errorf("pr.approve = %+v", approve)
	}
	if approve.IsRead() || !cfg.Actions("github")["pr.read"].IsRead() || cfg.Actions("github")["pr.push"].IsRead() {
		t.Error("IsRead is wrong")
	}

	wg := cfg.Scopes("github")["when-green"]
	if names := wg.Fetch.Names(); strings.Join(names, ",") != "pr,ci" {
		t.Errorf("when-green fetches = %v", names)
	}
	pr, _ := wg.Fetch.Get("pr")
	if strings.Join(pr.Paginate.Connections, ",") != "reviewThreads,reviews" || pr.RetryWhile.Times != 3 || pr.RetryWhile.Every.D() != 2*time.Second {
		t.Errorf("when-green pr fetch = %+v", pr)
	}
	c := cfg.Scopes("github")["consented"]
	if strings.Join(c.Let.Names(), ",") != "who,reacted,said" || c.Judge.Criteria != "consent-criteria.md" {
		t.Errorf("consented = %+v", c)
	}
	if replies, _ := c.Fetch.Get("replies"); !replies.Paginate.All {
		t.Error("replies should paginate")
	}
	if d := cfg.Scopes("github")["descends-from-base"]; d.Inputs["base"] != "sha" || d.Verify.Image != "sandbox" {
		t.Errorf("descends-from-base = %+v", d)
	}
}

// The when-green scope, evaluated over a recorded-looking fetch, approves only
// what today's rules approve.
func TestWhenGreenEvaluates(t *testing.T) {
	cfg := mustParse(t, docConfig(t))
	allow := cfg.Scopes("github")["when-green"].Allow
	head := "0123456789abcdef0123456789abcdef01234567"
	marker := "\n\n<!-- pr-reviewer run=3 call=1 sha=" + head + " -->"
	thread := func(resolved bool, login, body string) map[string]any {
		return map[string]any{"isResolved": resolved, "comments": map[string]any{"nodes": []any{
			map[string]any{"author": map[string]any{"login": login}, "body": body, "pullRequestReview": map[string]any{"body": ""}},
		}}}
	}
	vars := func(threads []any, reviews []any) map[string]any {
		return map[string]any{
			"me":      "jgchn",
			"config":  cfg.Values("github"),
			"request": map[string]any{"commit_id": head},
			"run":     map[string]any{"head_sha": head},
			"subject": map[string]any{},
			"ci":      map[string]any{"state": "success"},
			"pr": map[string]any{
				"headRefOid": head, "mergeable": "MERGEABLE", "author": map[string]any{"login": "alice"},
				"reviewThreads": map[string]any{"nodes": threads},
				"reviews":       map[string]any{"nodes": reviews},
			},
		}
	}
	tests := []struct {
		name    string
		threads []any
		reviews []any
		want    bool
	}{
		{"clean", nil, nil, true},
		{"open Jingles nit", []any{thread(false, "jgchn", "nit: rename"+marker)}, nil, true},
		{"open Jingles thread", []any{thread(false, "jgchn", "This leaks."+marker)}, nil, false},
		{"open human thread", []any{thread(false, "bob", "This leaks.")}, nil, true},
		{"resolved Jingles thread", []any{thread(true, "jgchn", "This leaks."+marker)}, nil, true},
		{"already approved this head", nil, []any{map[string]any{
			"author": map[string]any{"login": "jgchn"}, "body": "LGTM" + marker, "commit": map[string]any{"oid": head},
		}}, false},
		{"my own approval without a marker", nil, []any{map[string]any{
			"author": map[string]any{"login": "jgchn"}, "body": "LGTM", "commit": map[string]any{"oid": head},
		}}, true},
	}
	for _, tt := range tests {
		got, err := allow.Bool(context.Background(), vars(tt.threads, tt.reviews))
		if err != nil || got != tt.want {
			t.Errorf("%s: allow = %v, %v; want %v", tt.name, got, err, tt.want)
		}
	}
}

func TestDefaultsAndHelpers(t *testing.T) {
	cfg := mustParse(t, docConfig(t))
	if cfg.Limits.AgentJobs != 8 || cfg.Limits.AgentTimeout.D() != time.Hour || cfg.Limits.StaleAfter.D() != 48*time.Hour {
		t.Errorf("limits defaults = %+v", cfg.Limits)
	}
	if cfg.Issues.AskTimeout.D() != 72*time.Hour || cfg.Cluster.APIProxyPort != 8082 || cfg.Cluster.AgentsKept != 5 {
		t.Error("issues/cluster defaults wrong")
	}
	if len(cfg.Assigner.SensitivePaths) != 4 || cfg.CIApprover.MinAccountAge.D() != 30*24*time.Hour {
		t.Error("assigner/ci_approver defaults wrong")
	}
	if v, _ := cfg.Lookup("github", "posting.default"); v != "manual" {
		t.Errorf("config.posting.default = %v", v)
	}
	if got := cfg.ModelFor("pr-reviewer", "inherit"); got != "claude-opus-5-5" {
		t.Errorf("ModelFor = %q", got)
	}
	name, email := cfg.CommitIdentity()
	if name != "jgchn" || email != "jgchn@users.noreply.github.com" {
		t.Errorf("CommitIdentity = %q %q", name, email)
	}
	if got := cfg.GrantRepos("pr-reviewer", "github"); len(got) != 2 {
		t.Errorf("GrantRepos = %v", got)
	}
	ny := cfg.Location()
	for hour, want := range map[int]bool{21: true, 3: true, 8: false, 12: false, 19: false} {
		if got := cfg.InQuietHours(time.Date(2026, 12, 4, hour, 0, 0, 0, ny)); got != want {
			t.Errorf("InQuietHours(%d:00) = %v", hour, got)
		}
	}
	// test_quiet_hours_disabled: an empty window never holds a ping.
	if off := mustParse(t, []byte(minimal+"alerts: { quiet_hours: \"\" }\n")); off.InQuietHours(time.Date(2026, 12, 4, 23, 0, 0, 0, ny)) {
		t.Error("quiet hours with no window")
	}
	if l, err := cfg.StringList("github", "review.ignore_checks"); err != nil || len(l) != 1 || l[0] != "codecov/patch" {
		t.Errorf("StringList = %v, %v", l, err)
	}
	if v, ok := cfg.Lookup("github", "review.approve"); !ok || v != true {
		t.Errorf("Lookup(review.approve) = %v, %v", v, ok)
	}
	if v, _ := cfg.Lookup("github", "limits.stale_after"); v != 48*time.Hour {
		t.Errorf("durations reach CEL as durations, got %T", v)
	}
	if _, ok := cfg.Values("github")["agents"]; ok {
		t.Error("Values should leave out grants")
	}
	// JSON readers get the same keys, durations in seconds, and Values unchanged.
	js := cfg.JSONValues("github")
	b, err := json.Marshal(js)
	if err != nil {
		t.Fatal(err)
	}
	if ci := js["ci_approver"].(map[string]any); ci["min_account_age"] != float64(30*24*3600) || !strings.Contains(string(b), `"owner":"jgchn"`) {
		t.Errorf("JSONValues ci_approver = %v", ci)
	}
	if v, _ := cfg.Lookup("github", "ci_approver.min_account_age"); v != 30*24*time.Hour {
		t.Errorf("JSONValues changed Values: %T", v)
	}
}

const minimal = `
owner: jgchn
llm: { base_url: http://llm }
images: { agent: a, sandbox: s }
connections:
  github:
    adapter: github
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
		{name: "bad repo", base: strings.Replace(minimal, "[o/r]", "[o]", 1), want: "want owner/name"},
		{name: "bad timezone", extra: "timezone: Mars/Base\n", want: "timezone"},
		{name: "bad posting mode", base: strings.Replace(minimal, "repos: [o/r]", "repos: [o/r]\n    settings: { posting: { default: yolo } }", 1), want: "settings.posting.default"},
		{name: "bad duration", extra: "limits: { stale_after: 2 weeks }\n", want: "invalid duration"},
		{name: "bad quiet hours", extra: "alerts: { quiet_hours: late }\n", want: "alerts.quiet_hours"},
		{name: "alerts on no connection", extra: "alerts: { connection: chime }\n", want: "alerts.connection: no connection chime"},
		{name: "github alerts without issue", extra: "alerts: { connection: github }\n", want: "alerts.issue"},
		{name: "slack alerts to no webhook", base: minimal + slackConn, extra: "alerts: { connection: slack-digest, webhook: team }\n", want: "alerts.webhook"},
		{name: "slack post to an unknown webhook", base: strings.Replace(minimal+slackConn, "webhook: digest", "webhook: [digest, team]", 1), want: `webhook "team" is not one of the connection's secrets`},
		{name: "slack action unknown", base: minimal + slackConn + "      slack.dm: {}\n", want: "only action is slack.post"},
		{name: "routes on a slack action", base: strings.Replace(minimal+slackConn, "webhook: digest", "builtin: push", 1), want: "takes only the adapter's settings"},
		{name: "unknown action field", action: "pr.x: { builtin: push, webhook: a }", want: "unknown field webhook"},
		{name: "missing image", base: strings.Replace(minimal, "sandbox: s", "", 1), want: "images.sandbox: required"},
		{name: "duplicate key", extra: "owner: other\n", want: "already defined"},
		{name: "unknown action", extra: "agents: { a: { github: { act: [pr.nope] } } }\n", want: `unknown action "pr.nope"`},
		{name: "unknown scope", extra: "agents: { a: { github: { act: [pr.comment: mine] } } }\n", want: `unknown scope "mine"`},
		{name: "read under act", extra: "agents: { a: { github: { act: [pr.read] } } }\n", want: "is a read action"},
		{name: "write under read", extra: "agents: { a: { github: { read: [pr.comment] } } }\n", want: "not a read action"},
		{name: "two actions in one entry", extra: "agents: { a: { github: { act: [{pr.comment: own, pr.read: own}] } } }\n", want: "exactly one action"},
		{name: "max 0", extra: "agents: { a: { github: { act: [pr.comment: { max: 0 }] } } }\n", want: "max must be at least 1"},
		{name: "unknown entry key", extra: "agents: { a: { github: { act: [pr.comment: { limit: 1 }] } } }\n", want: "field limit not found"},
		{name: "bad target", extra: "agents: { a: { github: { act: [pr.comment: { target: org }] } } }\n", want: "target must be"},
		{name: "granted twice", extra: "agents: { a: { github: { act: [pr.comment, pr.comment: own] } } }\n", want: "granted twice"},
		{name: "repo not watched", extra: "agents: { a: { github: { repos: [x/y] } } }\n", want: "not a repo of connection github"},
		{name: "subjects syntax", extra: "agents: { a: { github: { subjects: 'subject.author ==' } } }\n", want: "agents.a.github.subjects"},
		{name: "subjects uses request", extra: "agents: { a: { github: { subjects: 'request.body == null' } } }\n", want: "undeclared reference"},
		{name: "subjects not bool", extra: "agents: { a: { github: { subjects: '\"x\"' } } }\n", want: "must be a bool"},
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
		{name: "scoped read", extra: "agents: { a: { github: { read: [pr.read: own] } } }\n", want: "reads take no scope"},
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
	_, err := Parse([]byte(minimal + "agents: { a: { github: { act: [pr.nope, pr.read] } } }\n"))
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

// connectionsExample is the issue's config.yaml example (#44, Part 5) for the
// adapters compiled in: two GitHub connections and grants grouped by them.
const connectionsExample = `
owner: jgchn
llm: { base_url: http://llm }
images: { agent: a, sandbox: s }
connections:
  github:
    adapter: github
    secrets: { write: jingles-github, read: jingles-github-read }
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
  github-jgchn:
    adapter: github
    secrets: { write: jingles-github-jgchn }
    repos: [jgchn/jingles]
    actions:
      pr.read: { rest: [{ method: GET, path: "/repos/{repo}/pulls/{number}" }] }
      issue.create: { rest: [{ method: POST, path: "/repos/{repo}/issues" }] }
    scopes:
      filed: { allow: "true", target: repo }
agents:
  pr-reviewer:
    github:
      subjects: subject.author == me || subject.requested_ever
      read: [pr.read]
      act:
        - pr.review: { max: 1 }
        - pr.thread.resolve: own
  digest:
    github: { read: [pr.read], target: repo }
    github-jgchn:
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
	reviewer, digest := agent{"pr-reviewer", "github", core.KindPR}, agent{name: "digest"}
	tests := []struct {
		name, old, new string
		agent          agent
		want           string // "" loads
	}{
		{name: "the example loads", agent: reviewer},
		{name: "the digest needs no subject connection", agent: digest},
		{name: "subjects on another kind", agent: agent{"pr-reviewer", "github", core.KindIssue}, want: "subject has no field requested_ever"},
		{name: "source on an undefined connection", agent: agent{"pr-reviewer", "github-other", core.KindPR}, want: "github-other is not in config.yaml's connections"},
		{name: "grant on an undefined connection", old: "  digest:\n", new: "  digest:\n    gitlab: { read: [pr.read] }\n", want: "agents.digest.gitlab: no connection gitlab"},
		{name: "unknown adapter", old: "adapter: github\n    secrets: { write: jingles-github-jgchn }", new: "adapter: gitlab\n    secrets: { write: jingles-github-jgchn }", want: `unknown adapter "gitlab"`},
		{name: "connection not an origin", old: "  github-jgchn:\n", new: "  github_jgchn:\n", want: "connections.github_jgchn: connection names"},
		{name: "connection not named after its adapter", old: "  github-jgchn:\n", new: "  jgchn:\n", want: "named github or github-<suffix>"},
		{name: "a read off the subject's connection without a target", agent: digest,
			old: "github: { read: [pr.read], target: repo }", new: "github: { read: [pr.read] }", want: "pr.read is off the subject's connection (none), so it needs target: repo"},
		{name: "a write off the subject's connection without a scope target", agent: digest,
			old: "filed: { allow: \"true\", target: repo }", new: "filed: { allow: \"true\" }", want: "issue.create is off the subject's connection (none), so it needs a scope"},
		{name: "subjects off the source's connection", agent: digest,
			old: "    github-jgchn:\n", new: "    github-jgchn:\n      subjects: \"true\"\n", want: "only the source's connection (none) has subjects"},
		// The GitHub adapter checks its own settings at load.
		{name: "a github connection without repos", old: "    repos: [jgchn/jingles]\n", new: "", want: "connections.github-jgchn: repos: list at least one owner/name"},
		{name: "a bad posting mode", old: "posting: { default: manual,", new: "posting: { default: sometimes,", want: `settings.posting.default: must be manual or auto, got "sometimes"`},
		{name: "an unknown github setting", old: "review: { approve: true,", new: "review: { aprove: true,", want: `unknown field "aprove"`},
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
				adp = "github"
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
	if v, _ := cfg.StringList("github", "posting.auto_authors"); len(v) != 1 || v[0] != "jgchn" {
		t.Errorf("config.posting.auto_authors on github = %v", v)
	}
	if v, _ := cfg.Lookup("github-jgchn", "posting.default"); v != "manual" {
		t.Errorf("config.posting.default on github-jgchn = %v, want the adapter's default", v)
	}
	if v, _ := cfg.Lookup("github", "review.approve"); v != true {
		t.Errorf("config.review.approve on github = %v", v)
	}
	if g := cfg.AdapterGrant("digest", "github"); len(g.Read) != 1 || g.Read[0].Target != TargetRepo {
		t.Errorf("a grant's target is its entries' default: %+v", g)
	}
}
