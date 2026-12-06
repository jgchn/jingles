package loadtest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapterkit/policy"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/engine/harness"
)

// docMinimal is the least config.yaml with a GitHub connection.
const docMinimal = `
owner: jgchn
llm: { base_url: http://llm }
images: { agent: a, sandbox: s }
connections:
  github:
    adapter: github
    scope: [o/r]
`

// docConfig is base.yaml with the example grants (doc-*.yaml) merged in, keeping key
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

func TestDesignDocExamplesLoad(t *testing.T) {
	cfg := parse(t, docConfig(t))

	r := cfg.Grant("pr-reviewer", "github")
	if r == nil || r.Subjects.Program() == nil {
		t.Fatal("pr-reviewer grant missing or its subjects not compiled")
	}
	want := []harness.GrantEntry{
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
	if f := cfg.Grant("pr-fixer", "github"); f.Act[0] != (harness.GrantEntry{Action: "pr.push"}) || f.Act[3] != (harness.GrantEntry{Action: "actions.rerun", Scope: "once", Max: 1}) {
		t.Errorf("pr-fixer act = %+v", f.Act)
	}
	if got := cfg.CallLimit(harness.GrantEntry{Action: "pr.comment.reply"}); got != 20 {
		t.Errorf("default call limit = %d", got)
	}

	v := vocab(t, cfg, "github")
	approve := v.Actions["pr.approve"]
	if len(approve.REST) != 1 || approve.REST[0].Require[0] != "commit_id" || len(approve.GraphQL) != 0 || len(approve.BodyFields) != 2 {
		t.Errorf("pr.approve = %+v", approve)
	}
	if approve.IsRead() || !v.Actions["pr.read"].IsRead() || v.Actions["pr.push"].IsRead() || !cfg.Actions("github")["pr.read"].Read {
		t.Error("IsRead is wrong")
	}

	wg := v.Scopes["when-green"]
	if names := wg.Fetch.Names(); strings.Join(names, ",") != "pr,ci" {
		t.Errorf("when-green fetches = %v", names)
	}
	pr, _ := wg.Fetch.Get("pr")
	if strings.Join(pr.Paginate.Connections, ",") != "reviewThreads,reviews" || pr.RetryWhile.Times != 3 || pr.RetryWhile.Every.D() != 2*time.Second {
		t.Errorf("when-green pr fetch = %+v", pr)
	}
	c := v.Scopes["consented"]
	if strings.Join(c.Let.Names(), ",") != "who,reacted,said" || c.Judge.Criteria != "consent-criteria.md" {
		t.Errorf("consented = %+v", c)
	}
	if replies, _ := c.Fetch.Get("replies"); !replies.Paginate.All {
		t.Error("replies should paginate")
	}
	if d := v.Scopes["descends-from-base"]; d.Inputs["base"] != "sha" || d.Verify.Image != "sandbox" {
		t.Errorf("descends-from-base = %+v", d)
	}
}

// The when-green scope, evaluated over a recorded-looking fetch, approves only
// what today's rules approve.
func TestWhenGreenEvaluates(t *testing.T) {
	cfg := parse(t, docConfig(t))
	allow := vocab(t, cfg, "github").Scopes["when-green"].Allow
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
	cfg := parse(t, docConfig(t))
	if cfg.Limits.AgentJobs != 8 || cfg.Limits.AgentTimeout.D() != time.Hour || cfg.Limits.StaleAfter.D() != 48*time.Hour {
		t.Errorf("limits defaults = %+v", cfg.Limits)
	}
	if cfg.Cluster.APIProxyPort != 8082 || cfg.Cluster.AgentsKept != 5 {
		t.Error("cluster defaults wrong")
	}
	if v, _ := cfg.Lookup("github", "posting.default"); v != "manual" {
		t.Errorf("config.posting.default = %v", v)
	}
	if got := cfg.ModelFor("pr-reviewer", "inherit"); got != "claude-opus-5-5" {
		t.Errorf("ModelFor = %q", got)
	}
	if id := cfg.CommitIdentity(nil); id.Name != "jgchn" || id.Email != "jgchn@localhost" {
		t.Errorf("CommitIdentity(nil) = %+v", id)
	}
	if id := cfg.CommitIdentity(ghadapter.Identity("jgchn")); id.Name != "jgchn" || id.Email != "jgchn@users.noreply.github.com" {
		t.Errorf("CommitIdentity(github's) = %+v", id)
	}
	if got := cfg.GrantScope("pr-reviewer", "github"); len(got) != 2 {
		t.Errorf("GrantScope = %v", got)
	}
	ny := cfg.Location()
	for hour, want := range map[int]bool{21: true, 3: true, 8: false, 12: false, 19: false} {
		if got := cfg.InQuietHours(time.Date(2026, 12, 4, hour, 0, 0, 0, ny)); got != want {
			t.Errorf("InQuietHours(%d:00) = %v", hour, got)
		}
	}
	// test_quiet_hours_disabled: an empty window never holds a ping.
	if off := parse(t, []byte(docMinimal+"alerts: { quiet_hours: \"\" }\n")); off.InQuietHours(time.Date(2026, 12, 4, 23, 0, 0, 0, ny)) {
		t.Error("quiet hours with no window")
	}
	if l, err := policy.StringList(cfg.Values("github"), "review.ignore_checks"); err != nil || len(l) != 1 || l[0] != "codecov/patch" {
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
