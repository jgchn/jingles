package config

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/internal/policy"
)

// scriptGrants is the test base config (base.yaml and the design doc's examples, as
// docConfig) with config/agents/grants/assigner-ci-approver.yaml merged in, plus extra
// settings.
func scriptGrants(t *testing.T, extra string) *Config {
	t.Helper()
	var root yaml.Node
	for _, f := range []string{
		filepath.Join("testdata", "base.yaml"),
		filepath.Join("testdata", "doc-grants.yaml"),
		filepath.Join("testdata", "doc-actions-scopes.yaml"),
		filepath.Join("testdata", "doc-verify-consented.yaml"),
		filepath.Join("..", "..", "..", "config", "agents", "grants", "assigner-ci-approver.yaml"),
	} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var n yaml.Node
		if err := yaml.Unmarshal(b, &n); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		if root.Kind == 0 {
			root = n
		} else {
			mergeMappings(root.Content[0], n.Content[0])
		}
	}
	if extra != "" {
		var n yaml.Node
		if err := yaml.Unmarshal([]byte(extra), &n); err != nil {
			t.Fatal(err)
		}
		mergeMappings(root.Content[0], n.Content[0])
	}
	b, err := yaml.Marshal(&root)
	if err != nil {
		t.Fatal(err)
	}
	return mustParse(t, b)
}

func TestScriptAgentGrantsLoad(t *testing.T) {
	cfg := scriptGrants(t, "")
	if g := cfg.Agents["pr-assigner"]; g == nil || g.Act[0] != (GrantEntry{Action: "pr.review.request", Scope: "me-once", Max: 1}) {
		t.Errorf("pr-assigner grant = %+v", g)
	}
	if g := cfg.Agents["pr-ci-approver"]; g == nil || g.Act[0] != (GrantEntry{Action: "actions.runs.approve", Scope: "held-at-head"}) {
		t.Errorf("pr-ci-approver grant = %+v", g)
	}
	for _, a := range []string{"pr.timeline.read", "commits.read", "discussion.read", "search.issues.read", "user.teams.read", "user.read", "actions.runs.read"} {
		if !cfg.Actions[a].IsRead() {
			t.Errorf("%s should be a read", a)
		}
	}
}

// eval runs a scope's allow over vars, with config and me filled in.
func eval(t *testing.T, cfg *Config, e *policy.Expr, vars map[string]any) bool {
	t.Helper()
	vars[policy.VarMe], vars[policy.VarConfig] = cfg.Owner, cfg.Values()
	ok, err := e.Bool(context.Background(), vars)
	if err != nil {
		t.Logf("%s: %v", e.Source, err)
	}
	return ok && err == nil
}

func TestMeOnce(t *testing.T) {
	cfg := scriptGrants(t, "")
	allow := &cfg.Scopes["me-once"].Allow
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
	allow := &auto.Scopes["held-at-head"].Allow
	if !eval(t, auto, allow, vars(nil, nil)) {
		t.Error("a held run at the head should be allowed in auto mode")
	}
	suggest := scriptGrants(t, "")
	if eval(t, suggest, &suggest.Scopes["held-at-head"].Allow, vars(nil, nil)) {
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
	when := &cfg.Actions["discussion.read"].GraphQL[0].When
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
