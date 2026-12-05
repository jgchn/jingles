package loadtest

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapterkit/policy"
	"github.com/jgchn/jingles/engine/internal/config"
)

// scriptCluster is the least of config.yaml besides the shipped grants files.
const scriptCluster = `
owner: jgchn
connections:
  github:
    adapter: github
    repos: [inference-sim/inference-sim, inference-sim/accuracy-dashboard]
llm: { base_url: "http://litellm" }
images: { agent: agent-img, sandbox: sandbox-img }
`

// scriptGrants is scriptCluster with every config/agents/grants/*.yaml merged in, as
// deploy assembles config.yaml, plus extra settings.
func scriptGrants(t *testing.T, extra string) *config.Config {
	t.Helper()
	var root yaml.Node
	if err := yaml.Unmarshal([]byte(scriptCluster), &root); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join("..", "..", "..", "..", "..", "config", "agents", "grants", "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no grants files: %v", err)
	}
	if extra != "" {
		files = append(files, "")
	}
	for _, f := range files {
		b := []byte(extra)
		if f != "" {
			if b, err = os.ReadFile(f); err != nil {
				t.Fatal(err)
			}
		}
		var n yaml.Node
		if err := yaml.Unmarshal(b, &n); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		replaceMerge(root.Content[0], n.Content[0])
	}
	b, err := yaml.Marshal(&root)
	if err != nil {
		t.Fatal(err)
	}
	return parse(t, b)
}

// replaceMerge merges mappings key by key; any other value replaces the one before.
func replaceMerge(dst, src *yaml.Node) {
	for i := 0; i < len(src.Content); i += 2 {
		k, v := src.Content[i], src.Content[i+1]
		found := false
		for j := 0; j < len(dst.Content); j += 2 {
			if dst.Content[j].Value != k.Value {
				continue
			}
			found = true
			if dst.Content[j+1].Kind == yaml.MappingNode && v.Kind == yaml.MappingNode {
				replaceMerge(dst.Content[j+1], v)
			} else {
				dst.Content[j+1] = v
			}
		}
		if !found {
			dst.Content = append(dst.Content, k, v)
		}
	}
}

func TestScriptAgentGrantsLoad(t *testing.T) {
	cfg := scriptGrants(t, "")
	if g := cfg.Grant("pr-assigner", "github"); g == nil || g.Act[0] != (config.GrantEntry{Action: "pr.review.request", Scope: "me-once", Max: 1}) {
		t.Errorf("pr-assigner grant = %+v", g)
	}
	if g := cfg.Grant("pr-ci-approver", "github"); g == nil || g.Act[0] != (config.GrantEntry{Action: "actions.runs.approve", Scope: "held-at-head"}) {
		t.Errorf("pr-ci-approver grant = %+v", g)
	}
	// The digest's schedule subject has no connection, so every grant is off it.
	if err := cfg.CheckAgent("daily-digest", "", "schedule", "slot"); err != nil {
		t.Errorf("daily-digest: %v", err)
	}
	for _, a := range []string{"issue.timeline.read", "commits.read", "discussion.read", "search.read", "user.teams.read", "user.read", "actions.runs.read"} {
		if !cfg.Actions("github")[a].Read {
			t.Errorf("%s should be a read", a)
		}
	}
}

// eval runs a scope's allow over vars, with config and me filled in.
func eval(t *testing.T, cfg *config.Config, e *policy.Expr, vars map[string]any) bool {
	t.Helper()
	vars[policy.VarMe], vars[policy.VarConfig] = cfg.Owner, cfg.Values("github")
	ok, err := e.Bool(context.Background(), vars)
	if err != nil {
		t.Logf("%s: %v", e.Source, err)
	}
	return ok && err == nil
}

func TestMeOnce(t *testing.T) {
	cfg := scriptGrants(t, "")
	allow := &vocab(t, cfg, "github").Scopes["me-once"].Allow
	user := func(l string) map[string]any { return map[string]any{"login": l} }
	vars := func(body map[string]any, prMut func(map[string]any), timeline []any) map[string]any {
		pr := map[string]any{"state": "open", "user": user("alice"), "requested_reviewers": []any{user("bob")}}
		if prMut != nil {
			prMut(pr)
		}
		return map[string]any{
			"request": map[string]any{"body": body},
			"subject": map[string]any{"requested_ever": false},
			"run":     map[string]any{"head_sha": "a"},
			"pr":      pr, "timeline": timeline,
		}
	}
	me := map[string]any{"reviewers": []any{"jgchn"}}
	team := map[string]any{"event": "review_requested", "requested_team": map[string]any{"slug": "sim"}}
	if !eval(t, cfg, allow, vars(me, nil, []any{team, map[string]any{"event": "commented"}})) {
		t.Error("me, never requested, should be allowed")
	}
	for name, v := range map[string]map[string]any{
		"another reviewer": vars(map[string]any{"reviewers": []any{"jgchn", "bob"}}, nil, nil),
		"a team too":       vars(map[string]any{"reviewers": []any{"jgchn"}, "team_reviewers": []any{"sim"}}, nil, nil),
		"someone else":     vars(map[string]any{"reviewers": []any{"bob"}}, nil, nil),
		"closed":           vars(me, func(p map[string]any) { p["state"] = "closed" }, nil),
		"my PR":            vars(me, func(p map[string]any) { p["user"] = user("JGCHN") }, nil),
		"requested now":    vars(me, func(p map[string]any) { p["requested_reviewers"] = []any{user("jgchn")} }, nil),
		"requested before": vars(me, nil, []any{map[string]any{"event": "review_requested", "requested_reviewer": user("JgChn")}}),
	} {
		if eval(t, cfg, allow, v) {
			t.Errorf("%s: allowed", name)
		}
	}
}

func TestHeldAtHead(t *testing.T) {
	head := "1111111111111111111111111111111111111111"
	vars := func(held, pr map[string]any) map[string]any {
		h := map[string]any{"event": "pull_request", "conclusion": "action_required", "head_sha": head}
		p := map[string]any{"state": "open", "draft": false, "head": map[string]any{"sha": head}}
		for k, v := range held {
			h[k] = v
		}
		for k, v := range pr {
			p[k] = v
		}
		return map[string]any{
			"request": map[string]any{}, "subject": map[string]any{},
			"run": map[string]any{"head_sha": head}, "held": h, "pr": p,
		}
	}
	auto := scriptGrants(t, "ci_approver: { mode: auto }\n")
	allow := &vocab(t, auto, "github").Scopes["held-at-head"].Allow
	if !eval(t, auto, allow, vars(nil, nil)) {
		t.Error("a held run at the head should be allowed in auto mode")
	}
	suggest := scriptGrants(t, "")
	if eval(t, suggest, &vocab(t, suggest, "github").Scopes["held-at-head"].Allow, vars(nil, nil)) {
		t.Error("suggest mode approves nothing")
	}
	for name, v := range map[string]map[string]any{
		"already running": vars(map[string]any{"conclusion": nil}, nil),
		"not the PR's CI": vars(map[string]any{"event": "issue_comment"}, nil),
		"another head":    vars(map[string]any{"head_sha": "2222222222222222222222222222222222222222"}, nil),
		"pushed since":    vars(nil, map[string]any{"head": map[string]any{"sha": "3333333333333333333333333333333333333333"}}),
		"closed":          vars(nil, map[string]any{"state": "closed"}),
		"draft":           vars(nil, map[string]any{"draft": true}),
	} {
		if eval(t, auto, allow, v) {
			t.Errorf("%s: allowed", name)
		}
	}
}

func TestDiscussionReadOnlyInWatchedRepos(t *testing.T) {
	cfg := scriptGrants(t, "")
	when := &vocab(t, cfg, "github").Actions["discussion.read"].GraphQL[0].When
	req := func(owner, name string) map[string]any {
		return map[string]any{"request": map[string]any{"body": map[string]any{"owner": owner, "name": name}}}
	}
	if !eval(t, cfg, when, req("inference-sim", "accuracy-dashboard")) {
		t.Error("a watched repo should match")
	}
	if eval(t, cfg, when, req("someone", "else")) {
		t.Error("an unwatched repo should not match")
	}
}
