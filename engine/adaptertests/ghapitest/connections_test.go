package ghapitest

import (
	"context"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghconf"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/engine/internal/config"
)

// A run whose subject is on github calling another connection, github-b: nothing
// there is bound to the subject, so a read reaches only github-b's repos, and only
// through an entry with target: repo.
func TestCallsOffTheSubjectsConnection(t *testing.T) {
	h := newHarness(t)
	b := *h.cfg.Connections["github"]
	b.Scope = []string{"other/b"}
	h.cfg.Connections["github-b"] = &b
	h.cfg.Agents["tester"]["github-b"] = &config.Grant{Read: []config.GrantEntry{
		{Action: "pr.read", Target: ghconf.TargetRepo},
		{Action: "pr.files.read"}, // config.yaml refuses this at load; the proxy does too
	}}
	ghB := newFakeGitHub()
	ghB.on("GET /repos/other/b/pulls/5", 200, map[string]any{"number": 5})
	ghB.on("GET /repos/other/b/pulls/5/files", 200, []any{})
	ghB.on("GET /repos/"+repo+"/pulls/42", 200, map[string]any{"number": 42})
	d := h.deps["github"]
	d.GitHub = ghB
	h.deps["github-b"] = d
	h.ads.Conns.Discover(context.Background()) // github-b's adapter reports, as on a reload
	token, run := h.newRun("tester")

	if res := h.do(token, "GET", "/github-b/repos/other/b/pulls/5", nil); res.status != 200 {
		t.Errorf("a target: repo read in github-b's repos: %d %s", res.status, res.body)
	}
	for path, want := range map[string]string{
		"/github-b/repos/" + repo + "/pulls/42": "not one of github-b's repos",
		"/github-b/repos/other/b/pulls/5/files": "needs target: repo",
	} {
		if res := h.do(token, "GET", path, nil); res.status != 403 || !strings.Contains(res.refused(), want) {
			t.Errorf("GET %s: %d %s, want a refusal saying %q", path, res.status, res.body, want)
		}
	}
	if len(ghB.calls) != 1 || len(h.gh.calls) != 0 {
		t.Errorf("forwarded %d calls to github-b and %d to github, want 1 and 0", len(ghB.calls), len(h.gh.calls))
	}
	es := h.audit(run.ID)
	if len(es) != 3 || es[0].Outcome != core.AuditOK || es[1].Outcome != core.AuditRefused || es[2].Outcome != core.AuditRefused {
		t.Errorf("audit: %+v", es)
	}
}

// On the subject's own connection a write is bound to the subject even when its
// scope names target: repo, which reaches only off that connection.
func TestScopeTargetOnTheSubjectsConnection(t *testing.T) {
	h := newHarness(t)
	h.cfg.Connections["github"].Scopes["anywhere"] = raw(t, "{ allow: 'true', target: repo }")
	h.cfg.Grant("tester", "github").ActEntry("pr.comment").Scope = "anywhere"
	h.gh.on("POST /repos/"+repo+"/issues/42/comments", 201, map[string]any{"id": 1})
	h.gh.on("POST /repos/"+repo+"/issues/43/comments", 201, map[string]any{"id": 2})
	h.gh.on("GET /repos/"+repo+"/issues/43", 200, map[string]any{
		"number": 43, "pull_request": map[string]any{}, "user": map[string]any{"login": "someone"}, "state": "open",
	})
	token, _ := h.newRun("tester")

	if res := h.do(token, "POST", "/github/repos/"+repo+"/issues/42/comments", map[string]any{"body": "hi"}); res.status != 201 {
		t.Errorf("a comment on the subject: %d %s", res.status, res.body)
	}
	if res := h.do(token, "POST", "/github/repos/"+repo+"/issues/43/comments", map[string]any{"body": "there"}); res.status != 403 || !strings.Contains(res.refused(), "not this run's subject") {
		t.Errorf("a comment on another PR of the subject's repo: %d %s, want a refusal", res.status, res.body)
	}
	posts := 0
	for _, c := range h.gh.calls {
		if r, ok := c.(ghcore.RESTRequest); ok && r.Method == "POST" {
			posts++
		}
	}
	if posts != 1 {
		t.Errorf("forwarded %d writes, want 1", posts)
	}
}

// A call to a connection config.yaml lacks, or one the agent has no grant on, is
// refused before any adapter sees it, and audited.
func TestUnknownAndUngrantedConnections(t *testing.T) {
	h := newHarness(t)
	b := *h.cfg.Connections["github"]
	h.cfg.Connections["github-b"] = &b
	token, run := h.newRun("tester")
	for path, want := range map[string]int{
		"/nowhere/repos/" + repo + "/pulls/42":  404,
		"/github-b/repos/" + repo + "/pulls/42": 403,
		"/repos/" + repo + "/pulls/42":          404, // no connection named at all
	} {
		if res := h.do(token, "GET", path, nil); res.status != want {
			t.Errorf("GET %s: %d %s, want %d", path, res.status, res.body, want)
		}
	}
	if len(h.gh.calls) != 0 {
		t.Errorf("%d calls reached GitHub", len(h.gh.calls))
	}
	es := h.audit(run.ID)
	if len(es) != 3 {
		t.Fatalf("audit: %+v", es)
	}
	for _, e := range es {
		if e.Outcome != core.AuditRefused {
			t.Errorf("audit entry %s: %s", e.Path, e.Outcome)
		}
	}
}
