package config

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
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

	r := cfg.Agents["pr-reviewer"]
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
	if f := cfg.Agents["pr-fixer"]; f.Act[0] != (GrantEntry{Action: "pr.push"}) || f.Act[3] != (GrantEntry{Action: "actions.rerun", Scope: "once", Max: 1}) {
		t.Errorf("pr-fixer act = %+v", f.Act)
	}
	if got := cfg.CallLimit(GrantEntry{Action: "pr.comment.reply"}); got != 20 {
		t.Errorf("default call limit = %d", got)
	}

	approve := cfg.Actions["pr.approve"]
	if len(approve.REST) != 2 || approve.REST[0].Require[0] != "commit_id" || approve.GraphQL[0].Node["pullRequestReviewId"] != "PullRequestReview" {
		t.Errorf("pr.approve = %+v", approve)
	}
	if approve.IsRead() || !cfg.Actions["pr.read"].IsRead() || cfg.Actions["pr.push"].IsRead() {
		t.Error("IsRead is wrong")
	}

	wg := cfg.Scopes["when-green"]
	if names := wg.Fetch.Names(); strings.Join(names, ",") != "pr,ci" {
		t.Errorf("when-green fetches = %v", names)
	}
	pr, _ := wg.Fetch.Get("pr")
	if strings.Join(pr.Paginate.Connections, ",") != "reviewThreads,reviews" || pr.RetryWhile.Times != 3 || pr.RetryWhile.Every.D() != 2*time.Second {
		t.Errorf("when-green pr fetch = %+v", pr)
	}
	c := cfg.Scopes["consented"]
	if strings.Join(c.Let.Names(), ",") != "who,reacted,said" || c.Judge.Criteria != "consent-criteria.md" {
		t.Errorf("consented = %+v", c)
	}
	if replies, _ := c.Fetch.Get("replies"); !replies.Paginate.All {
		t.Error("replies should paginate")
	}
	if d := cfg.Scopes["descends-from-base"]; d.Inputs["base"] != "sha" || d.Verify.Image != "sandbox" {
		t.Errorf("descends-from-base = %+v", d)
	}
}

// The when-green scope, evaluated over a recorded-looking fetch, approves only
// what today's rules approve.
func TestWhenGreenEvaluates(t *testing.T) {
	cfg := mustParse(t, docConfig(t))
	allow := cfg.Scopes["when-green"].Allow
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
			"config":  cfg.Values(),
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
	if cfg.Limits.AgentJobs != 8 || cfg.Limits.AgentTimeout.D() != time.Hour || cfg.Review.StaleAfter.D() != 48*time.Hour {
		t.Errorf("limits/review defaults = %+v %+v", cfg.Limits, cfg.Review)
	}
	if cfg.Issues.AskTimeout.D() != 72*time.Hour || cfg.Cluster.APIProxyPort != 8082 || cfg.Cluster.AgentsKept != 5 {
		t.Error("issues/cluster defaults wrong")
	}
	if len(cfg.Assigner.SensitivePaths) != 4 || cfg.CIApprover.MinAccountAge.D() != 30*24*time.Hour {
		t.Error("assigner/ci_approver defaults wrong")
	}
	if cfg.PostingMode("JGChn") != ModeAuto || cfg.PostingMode("alice") != ModeManual {
		t.Error("PostingMode")
	}
	if got := cfg.ModelFor("pr-reviewer", "inherit"); got != "claude-opus-5-5" {
		t.Errorf("ModelFor = %q", got)
	}
	name, email := cfg.CommitIdentity()
	if name != "jgchn" || email != "jgchn@users.noreply.github.com" {
		t.Errorf("CommitIdentity = %q %q", name, email)
	}
	if got := cfg.GrantRepos("pr-reviewer"); len(got) != 2 {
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
	if l, err := cfg.StringList("review.ignore_checks"); err != nil || len(l) != 1 || l[0] != "codecov/patch" {
		t.Errorf("StringList = %v, %v", l, err)
	}
	if v, ok := cfg.Lookup("review.approve"); !ok || v != true {
		t.Errorf("Lookup(review.approve) = %v, %v", v, ok)
	}
	if v, _ := cfg.Lookup("review.stale_after"); v != 48*time.Hour {
		t.Errorf("durations reach CEL as durations, got %T", v)
	}
	if _, ok := cfg.Values()["agents"]; ok {
		t.Error("Values should leave out grants")
	}
	// JSON readers get the same keys, durations in seconds, and Values unchanged.
	js := cfg.JSONValues()
	b, err := json.Marshal(js)
	if err != nil {
		t.Fatal(err)
	}
	if ci := js["ci_approver"].(map[string]any); ci["min_account_age"] != float64(30*24*3600) || !strings.Contains(string(b), `"owner":"jgchn"`) {
		t.Errorf("JSONValues ci_approver = %v", ci)
	}
	if v, _ := cfg.Lookup("ci_approver.min_account_age"); v != 30*24*time.Hour {
		t.Errorf("JSONValues changed Values: %T", v)
	}
	t.Setenv("SLACK_WEBHOOK_URL", "https://example.com/x")
	if _, err := cfg.SlackWebhookURL(); err == nil || strings.Contains(err.Error(), "example.com") {
		t.Errorf("SlackWebhookURL error = %v", err)
	}
	t.Setenv("SLACK_WEBHOOK_URL", "https://hooks.slack.com/triggers/x")
	if _, err := cfg.SlackWebhookURL(); err != nil {
		t.Error(err)
	}
}

const minimal = `
owner: jgchn
repos: [o/r]
llm: { base_url: http://llm }
images: { agent: a, sandbox: s }
actions:
  pr.read: { rest: [{ method: GET, path: "/repos/{repo}/pulls/{number}" }] }
  pr.comment: { rest: [{ method: POST, path: "/repos/{repo}/issues/{number}/comments" }], body_fields: [body] }
scopes:
  own: { allow: "true" }
`

func TestMinimalLoads(t *testing.T) {
	mustParse(t, []byte(minimal))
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
		{name: "unknown nested key", extra: "review: { trigger: review-requested }\n", want: "field trigger not found"},
		{name: "fixer.authors moved to subjects", extra: "fixer: { authors: [jgchn] }\n", want: "field authors not found"},
		{name: "no owner", base: strings.Replace(minimal, "owner: jgchn", "", 1), want: "owner: required"},
		{name: "bad repo", base: strings.Replace(minimal, "[o/r]", "[o]", 1), want: "want owner/name"},
		{name: "bad timezone", extra: "timezone: Mars/Base\n", want: "timezone"},
		{name: "bad posting mode", extra: "posting: { my_prs: yolo }\n", want: "posting.my_prs"},
		{name: "bad duration", extra: "review: { stale_after: 2 weeks }\n", want: "invalid duration"},
		{name: "bad quiet hours", extra: "alerts: { quiet_hours: late }\n", want: "alerts.quiet_hours"},
		{name: "github sink without issue", extra: "alerts: { sink: github }\n", want: "alerts.github_issue"},
		{name: "unknown sink", extra: "alerts: { sink: chime }\n", want: "alerts.sink"},
		{name: "missing image", base: strings.Replace(minimal, "sandbox: s", "", 1), want: "images.sandbox: required"},
		{name: "duplicate key", extra: "owner: other\n", want: "already defined"},
		{name: "unknown action", extra: "agents: { a: { act: [pr.nope] } }\n", want: `unknown action "pr.nope"`},
		{name: "unknown scope", extra: "agents: { a: { act: [pr.comment: mine] } }\n", want: `unknown scope "mine"`},
		{name: "read under act", extra: "agents: { a: { act: [pr.read] } }\n", want: "is a read action"},
		{name: "write under read", extra: "agents: { a: { read: [pr.comment] } }\n", want: "not a read action"},
		{name: "two actions in one entry", extra: "agents: { a: { act: [{pr.comment: own, pr.read: own}] } }\n", want: "exactly one action"},
		{name: "max 0", extra: "agents: { a: { act: [pr.comment: { max: 0 }] } }\n", want: "max must be at least 1"},
		{name: "unknown entry key", extra: "agents: { a: { act: [pr.comment: { limit: 1 }] } }\n", want: "field limit not found"},
		{name: "bad target", extra: "agents: { a: { act: [pr.comment: { target: org }] } }\n", want: "target must be"},
		{name: "granted twice", extra: "agents: { a: { act: [pr.comment, pr.comment: own] } }\n", want: "granted twice"},
		{name: "repo not watched", extra: "agents: { a: { repos: [x/y] } }\n", want: "not a watched repo"},
		{name: "subjects syntax", extra: "agents: { a: { subjects: 'subject.author ==' } }\n", want: "agents.a.subjects"},
		{name: "subjects uses request", extra: "agents: { a: { subjects: 'request.body == null' } }\n", want: "undeclared reference"},
		{name: "subjects not bool", extra: "agents: { a: { subjects: '\"x\"' } }\n", want: "must be a bool"},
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
		{name: "scoped read", extra: "agents: { a: { read: [pr.read: own] } }\n", want: "reads take no scope"},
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
			y = strings.Replace(y, "actions:\n", "actions:\n  "+tt.action+"\n", 1)
		}
		if tt.scope != "" {
			y = strings.Replace(y, "scopes:\n", "scopes:\n  "+tt.scope+"\n", 1)
		}
		_, err := Parse([]byte(y + tt.extra))
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, err, tt.want)
		}
	}
}

func TestAllErrorsReported(t *testing.T) {
	_, err := Parse([]byte(minimal + "agents: { a: { act: [pr.nope, pr.read] } }\n"))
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
