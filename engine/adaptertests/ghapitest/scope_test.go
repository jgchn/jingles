package ghapitest

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/mirror"
	"github.com/jgchn/jingles/engine/internal/host"
)

func marker(agent string, run int64) string {
	return fmt.Sprintf("<!-- %s run=%d call=1 sha=%s -->", agent, run, head)
}

// The design doc's own: only threads Jingles started.
func TestScopeOwn(t *testing.T) {
	const resolve = `mutation { resolveReviewThread(input: {threadId: "T_1"}) { thread { isResolved } } }`
	tests := []struct {
		name, author, body string
		ok                 bool
	}{
		{"a Jingles thread", "jgchn", "Fix this.\n\n" + marker("pr-reviewer", 3), true},
		{"my own thread, no marker", "jgchn", "Fix this.", false},
		{"someone else's thread with a copied marker", "mallory", "Fix this.\n\n" + marker("pr-reviewer", 3), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.snaps.snap.(*ghclient.PR).RequestedEver = true
			var scopeVars, forwarded []map[string]any
			h.gh.graphql = func(req core.GraphQLRequest) (*core.Response, error) {
				switch {
				case req.Query == ghapi.NodeQuery:
					return nodeAnswer("PullRequestReviewThread", repo, 42), nil
				case strings.Contains(req.Query, "comments(first:1)"):
					scopeVars = append(scopeVars, req.Variables)
					return jsonResp(200, map[string]any{"data": map[string]any{"node": map[string]any{
						"comments": map[string]any{"nodes": []any{map[string]any{
							"author": map[string]any{"login": tt.author}, "body": tt.body,
							"pullRequestReview": map[string]any{"body": ""},
						}}},
					}}}), nil
				}
				forwarded = append(forwarded, req.Variables)
				return jsonResp(200, map[string]any{"data": map[string]any{}}), nil
			}
			token, _ := h.newRun("pr-reviewer")
			res := h.gql(token, resolve, nil)
			if len(scopeVars) != 1 || scopeVars[0]["id"] != "T_1" || scopeVars[0]["id"] == nil {
				t.Fatalf("scope fetch vars = %v", scopeVars)
			}
			if tt.ok != (res.status == 200) || tt.ok != (len(forwarded) == 1) {
				t.Errorf("got %d %s, forwarded %d", res.status, res.body, len(forwarded))
			}
			if !tt.ok && !strings.Contains(res.refused(), "scope own does not allow this") {
				t.Errorf("refusal = %q", res.refused())
			}
		})
	}
}

// The design doc's when-green, with both pages of threads read and mergeable
// read again while UNKNOWN.
func TestScopeWhenGreen(t *testing.T) {
	approve := map[string]any{"event": "APPROVE", "commit_id": head, "body": "LGTM"}
	tests := []struct {
		name        string
		page2Thread string // the body of an open Jingles thread on the second page
		reviews     []any
		ci          string
		commit      string
		snapHead    string
		status      int
		refuse      string
	}{
		{name: "green", page2Thread: "nit: rename it\n\n" + marker("pr-reviewer", 3), ci: ghclient.CISuccess, status: 200},
		{name: "no checks", page2Thread: "**nit** spacing\n\n" + marker("pr-reviewer", 3), ci: ghclient.CINone, status: 200},
		{name: "an open thread on page two", page2Thread: "This leaks.\n\n" + marker("pr-reviewer", 3), ci: ghclient.CISuccess,
			status: 403, refuse: "scope when-green does not allow this"},
		{name: "held CI", page2Thread: "nit: x\n\n" + marker("pr-reviewer", 3), ci: ghclient.CIAwaitingApproval,
			status: 403, refuse: "when-green"},
		{name: "already approved this head", page2Thread: "nit: x\n\n" + marker("pr-reviewer", 3), ci: ghclient.CISuccess,
			reviews: []any{map[string]any{"author": map[string]any{"login": "jgchn"}, "body": "LGTM\n\n" + marker("pr-reviewer", 2),
				"commit": map[string]any{"oid": head}}},
			status: 403, refuse: "when-green"},
		{name: "another commit", commit: head2, ci: ghclient.CISuccess, status: 403, refuse: "must be this run's head"},
		{name: "the head moved", snapHead: head2, ci: ghclient.CISuccess, status: 409, refuse: "head moved"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			snap := h.snaps.snap.(*ghclient.PR)
			snap.RequestedEver = true
			h.snaps.ci = ghclient.CI{State: tt.ci}
			token, run := h.newRun("pr-reviewer")
			if tt.snapHead != "" {
				snap.HeadSHA = tt.snapHead
			}
			reads := 0
			h.gh.graphql = func(req core.GraphQLRequest) (*core.Response, error) {
				if req.Variables["id"] != "PR_42" {
					return nil, fmt.Errorf("unexpected query %s", req.Query)
				}
				reads++
				mergeable := "MERGEABLE"
				if reads == 1 {
					mergeable = "UNKNOWN"
				}
				threads := map[string]any{
					"pageInfo": map[string]any{"hasNextPage": true, "endCursor": "c1"},
					"nodes": []any{map[string]any{"isResolved": true, "comments": map[string]any{"nodes": []any{
						map[string]any{"author": map[string]any{"login": "jgchn"}, "body": "Old.\n\n" + marker("pr-reviewer", 1)}}}}},
				}
				if strings.Contains(req.Query, `after: "c1"`) {
					threads = map[string]any{
						"pageInfo": map[string]any{"hasNextPage": false, "endCursor": "c2"},
						"nodes": []any{map[string]any{"isResolved": false, "comments": map[string]any{"nodes": []any{
							map[string]any{"author": map[string]any{"login": "jgchn"}, "body": tt.page2Thread}}}}},
					}
				}
				reviews := tt.reviews
				if reviews == nil {
					reviews = []any{}
				}
				return jsonResp(200, map[string]any{"data": map[string]any{"node": map[string]any{
					"headRefOid": head, "mergeable": mergeable, "author": map[string]any{"login": "someone"},
					"reviewThreads": threads,
					"reviews":       map[string]any{"pageInfo": map[string]any{"hasNextPage": false}, "nodes": reviews},
				}}}), nil
			}
			body := approve
			if tt.commit != "" {
				body = map[string]any{"event": "APPROVE", "commit_id": tt.commit}
			}
			res := h.do(token, "POST", "/github/repos/"+repo+"/pulls/42/reviews", body)
			if res.status != tt.status || !strings.Contains(res.refused(), tt.refuse) {
				t.Fatalf("got %d %s; want %d %q", res.status, res.body, tt.status, tt.refuse)
			}
			if tt.status != 200 {
				if len(h.reviews.got) != 0 {
					t.Error("a refused approval reached review delivery")
				}
				return
			}
			// UNKNOWN, then MERGEABLE, then page two of the threads.
			if reads != 3 {
				t.Errorf("GraphQL reads = %d, want 3", reads)
			}
			if len(h.snaps.ignored) != 1 || !slices.Equal(h.snaps.ignored[0], []string{"codecov/patch"}) {
				t.Errorf("ci ignore_checks = %v", h.snaps.ignored)
			}
			if len(h.reviews.got) != 1 {
				t.Fatal("not delivered")
			}
			d := h.reviews.got[0]
			if d.Request.Action != "pr.approve" || d.Mode != "auto" || d.Request.CommitID() != head ||
				!strings.HasSuffix(d.Request.Body["body"].(string), d.Marker.String()) || d.Marker.Run != run.ID {
				t.Errorf("delivery = %+v %+v", d, d.Request)
			}
			// max: 1.
			if res := h.do(token, "POST", "/github/repos/"+repo+"/pulls/42/reviews", map[string]any{"event": "APPROVE", "commit_id": head, "body": "again"}); res.status != 403 || !strings.Contains(res.refused(), "1 times per run") {
				t.Errorf("second approval: %d %s", res.status, res.body)
			}
		})
	}
}

// The design doc's consented: the ask comes from the audit log, and only the
// assignee's reactions and replies count.
func TestScopeConsented(t *testing.T) {
	const comments = "/repos/" + repo + "/issues/7/comments"
	reactions := "GET /repos/" + repo + "/issues/comments/1001/reactions"
	replies := "GET " + comments + "?since=2026-12-04T15%3A00%3A00Z"
	reply := func(id int, who, body string) map[string]any {
		return map[string]any{"id": id, "user": map[string]any{"login": who}, "body": body}
	}
	tests := []struct {
		name      string
		ask       bool // the agent asked alice first
		reactions []any
		replies   []any
		judge     bool
		judged    []string // what the judge read, nil if it was skipped
		ok        bool
	}{
		{name: "alice said yes", ask: true, reactions: []any{},
			replies: []any{reply(1001, "jgchn", "@alice?"), reply(1002, "bob", "yes, assign her"), reply(1003, "alice", "sure, I'll take it")},
			judge:   true, judged: []string{"sure, I'll take it"}, ok: true},
		{name: "alice reacted", ask: true,
			reactions: []any{map[string]any{"user": map[string]any{"login": "alice"}, "content": "+1"}},
			replies:   []any{}, ok: true},
		{name: "only bob answered", ask: true,
			reactions: []any{map[string]any{"user": map[string]any{"login": "bob"}, "content": "+1"}},
			replies:   []any{reply(1002, "bob", "she agrees")}, ok: false},
		{name: "the judge said no", ask: true, reactions: []any{},
			replies: []any{reply(1003, "alice", "no thanks")}, judge: false, judged: []string{"no thanks"}, ok: false},
		{name: "never asked", ask: false, ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.issue(7, "someone")
			h.judge.answer = tt.judge
			h.gh.on("POST "+comments, 201, map[string]any{"id": 1001, "html_url": "https://github.com/x#c1001"})
			h.gh.on(reactions, 200, tt.reactions)
			h.gh.on(replies, 200, tt.replies)
			h.gh.on("POST /repos/"+repo+"/issues/7/assignees", 201, map[string]any{"number": 7})
			token, _ := h.newRun("issue-reviewer")
			if tt.ask {
				if res := h.do(token, "POST", "/github"+comments, map[string]any{"body": "@alice would you like to take this?"}); res.status != 201 {
					t.Fatalf("ask: %d %s", res.status, res.body)
				}
			}
			res := h.do(token, "POST", "/github/repos/"+repo+"/issues/7/assignees", map[string]any{"assignees": []any{"alice"}})
			if tt.ok != (res.status == 201) {
				t.Fatalf("assign: %d %s", res.status, res.body)
			}
			var judged []string
			if len(h.judge.inputs) > 0 {
				judged = h.judge.inputs[0]
			}
			if !slices.Equal(judged, tt.judged) {
				t.Errorf("the judge read %q, want %q", judged, tt.judged)
			}
		})
	}
}

func TestScopeVerify(t *testing.T) {
	h := newHarness(t)
	h.cfg.Grant("tester", "github").ActEntry("issue.close").Scope = "descends-from-base"
	h.gh.on("PATCH /repos/"+repo+"/issues/42", 200, map[string]any{"id": 1})
	token, _ := h.newRun("tester")
	res := h.do(token, "PATCH", "/github/repos/"+repo+"/issues/42", map[string]any{"state": "closed", "base": head, "new": head2})
	if res.status != 200 || len(h.verify.env) != 1 || h.verify.env[0]["BASE"] != head || h.verify.env[0]["NEW"] != head2 {
		t.Fatalf("got %d %s, verify env %v", res.status, res.body, h.verify.env)
	}
	if want := mirror.Dir(host.DataDir(h.cfg.Cluster.DataDir, "github"), repo); h.verify.sources[0] != want {
		t.Errorf("verify source %s, want the run's mirror %s", h.verify.sources[0], want)
	}
	// A value that is not a sha never reaches the script.
	res = h.do(token, "PATCH", "/github/repos/"+repo+"/issues/42", map[string]any{"state": "closed", "base": "--upload-pack=x", "new": head2})
	if res.status != 403 || !strings.Contains(res.refused(), "input base is not a sha") || len(h.verify.env) != 1 {
		t.Errorf("got %d %s", res.status, res.body)
	}
	h.verify.answer = false
	res = h.do(token, "PATCH", "/github/repos/"+repo+"/issues/42", map[string]any{"state": "closed", "base": head, "new": head2})
	if res.status != 403 || !strings.Contains(res.refused(), "verify said no") {
		t.Errorf("got %d %s", res.status, res.body)
	}
}
