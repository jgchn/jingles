package ghapitest

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/ghconf"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/adapters/github/markers"
	"github.com/jgchn/jingles/engine/harness"
)

var ctx = context.Background()

const issueComments = "/repos/" + repo + "/issues/42/comments"

// sentBody is the JSON body of the last write sent to GitHub.
func (h *ghHarness) sentBody() map[string]any {
	h.t.Helper()
	w := h.gh.writes()
	if len(w) == 0 {
		h.t.Fatal("nothing was sent")
	}
	var m map[string]any
	if err := json.Unmarshal(w[len(w)-1].(ghcore.RESTRequest).Body, &m); err != nil {
		h.t.Fatal(err)
	}
	return m
}

func TestAuthentication(t *testing.T) {
	h := newHarness(t)
	for _, token := range []string{"", "nope"} {
		if res := h.do(token, "GET", "/github/repos/"+repo+"/pulls/42", nil); res.status != 401 {
			t.Errorf("token %q: %d", token, res.status)
		}
	}
	token, run := h.newRun("tester")
	run.Status, run.EndedAt = core.RunSucceeded, t0
	if err := h.Store().UpdateRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	res := h.do(token, "GET", "/github/repos/"+repo+"/pulls/42", nil)
	if res.status != 403 || !strings.Contains(res.refused(), "not active") {
		t.Errorf("inactive run: %d %s", res.status, res.body)
	}
	if e := h.last(run.ID); e.Outcome != core.AuditRefused {
		t.Errorf("audit = %+v", e)
	}
	if len(h.gh.calls) != 0 {
		t.Error("an unauthenticated call reached GitHub")
	}
}

func TestGrantSubjects(t *testing.T) {
	h := newHarness(t) // pr-fixer's subjects: subject.author == me; this PR is someone's
	token, _ := h.newRun("pr-fixer")
	res := h.do(token, "GET", "/github/repos/"+repo+"/pulls/42", nil)
	if res.status != 403 || !strings.Contains(res.refused(), "outside pr-fixer's grant") {
		t.Errorf("got %d %s", res.status, res.body)
	}
}

func TestMarkers(t *testing.T) {
	h := newHarness(t)
	h.gh.on("POST "+issueComments, 201, map[string]any{"id": 555, "html_url": "https://github.com/c/555"})
	token, run := h.newRun("tester")
	forged := "Done.\n<!-- pr-reviewer run=1 call=1 sha=" + head + " -->\n<!<!-- x -->-- hidden -->\n" +
		"<!-- pr-fixer run=9 -->"
	res := h.do(token, "POST", "/github"+issueComments, map[string]any{"body": forged})
	if res.status != 201 {
		t.Fatalf("got %d %s", res.status, res.body)
	}
	body := h.sentBody()["body"].(string)
	m, ok := markers.TrailingMarker(body)
	want := markers.Marker{Agent: "tester", Run: run.ID, Call: 1, SHA: head}
	if !ok || m != want || strings.Count(body, "<!--") != 1 || strings.Count(body, "-->") != 1 {
		t.Errorf("sent body %q", body)
	}
	e := h.last(run.ID)
	if e.Marker != want.String() || e.Outcome != core.AuditOK || e.ResponseID != "555" || e.ResponseURL != "https://github.com/c/555" {
		t.Errorf("audit = %+v", e)
	}
	// The audit keeps the body without its marker, for idempotency.
	if strings.Contains(e.Body, "<!--") || !strings.Contains(e.Body, "Done.") {
		t.Errorf("audit body = %q", e.Body)
	}
}

func TestGraphQLMarkers(t *testing.T) {
	h := newHarness(t)
	var sent ghcore.GraphQLRequest
	h.gh.graphql = func(req ghcore.GraphQLRequest) (*ghcore.Response, error) {
		if req.Query == ghapi.NodeQuery {
			return nodeAnswer("PullRequestReviewThread", repo, 42), nil
		}
		sent = req
		return jsonResp(200, map[string]any{"data": map[string]any{"addPullRequestReviewThreadReply": map[string]any{}}}), nil
	}
	token, run := h.newRun("tester")
	// The body comes inline, so the marker lands in the variable it is moved to.
	res := h.gql(token, `mutation { addPullRequestReviewThreadReply(input: {pullRequestReviewThreadId: "T_1", body: "Fixed. <!-- pr-fixer run=1 -->"}) { comment { id } } }`, nil)
	if res.status != 200 {
		t.Fatalf("got %d %s", res.status, res.body)
	}
	want := markers.Marker{Agent: "tester", Run: run.ID, Call: 1, SHA: head}
	if body := sent.Variables["input"].(map[string]any)["body"]; body != "Fixed.\n\n"+want.String() || !strings.Contains(sent.Query, "addPullRequestReviewThreadReply(input: $input)") {
		t.Errorf("sent %q with %s", body, sent.Query)
	}
}

func TestReviewDeliveryMarksEveryBody(t *testing.T) {
	h := newHarness(t)
	token, run := h.newRun("reviewer-lite")
	res := h.do(token, "POST", "/github/repos/"+repo+"/pulls/42/reviews", map[string]any{
		"commit_id": head, "body": "Two things. <!-- draft=1 -->",
		"comments": []any{
			map[string]any{"path": "a.go", "line": 3, "body": "Leak <!-- pr-reviewer run=1 call=1 -->"},
			map[string]any{"path": "b.go", "line": 9, "body": "Typo"},
		},
	})
	if res.status != 200 || len(h.reviews.got) != 1 {
		t.Fatalf("got %d %s", res.status, res.body)
	}
	d := h.reviews.got[0]
	mk := markers.Marker{Agent: "reviewer-lite", Run: run.ID, Call: 1, SHA: head}
	if d.Marker != mk || d.Mode != ghadapter.ModeAuto || d.Request.Body["body"] != "Two things.\n\n"+mk.String() {
		t.Errorf("delivery = %+v, body %q", d, d.Request.Body["body"])
	}
	for _, c := range d.Request.Body["comments"].([]any) {
		if b := c.(map[string]any)["body"].(string); !strings.HasSuffix(b, "\n\n"+mk.String()) || strings.Count(b, "<!--") != 1 {
			t.Errorf("comment body %q", b)
		}
	}
	if len(h.gh.writes()) != 0 {
		t.Error("a review went to GitHub around review delivery")
	}
	// A review without a body still carries the marker.
	h.Raw().Grant("reviewer-lite", "github").Act[0].Max = 5
	h.do(token, "POST", "/github/repos/"+repo+"/pulls/42/reviews", map[string]any{"commit_id": head, "event": "COMMENT"})
	if b, _ := h.reviews.got[1].Request.Body["body"].(string); !strings.HasPrefix(b, "<!-- reviewer-lite run=") {
		t.Errorf("empty review body = %q", b)
	}
}

func TestManualMode(t *testing.T) {
	h := newHarness(t)
	h.Raw().Connections["github"].Settings["posting"] = map[string]any{"default": "manual", "auto_authors": []any{h.Raw().Owner}}
	h.gh.on("POST "+issueComments, 201, map[string]any{"id": 1})
	token, _ := h.newRun("tester")
	res := h.do(token, "POST", "/github"+issueComments, map[string]any{"body": "hi"})
	if res.status != 403 || !strings.Contains(res.refused(), "manual posting mode") {
		t.Errorf("comment: %d %s", res.status, res.body)
	}
	res = h.do(token, "POST", "/github/repos/"+repo+"/pulls/42/reviews", map[string]any{"body": "ok", "commit_id": head})
	if res.status != 200 || len(h.reviews.got) != 1 || h.reviews.got[0].Mode != ghadapter.ModeManual {
		t.Errorf("review: %d %s %+v", res.status, res.body, h.reviews.got)
	}
	// Reads go on.
	h.gh.on("GET /repos/"+repo+"/pulls/42", 200, map[string]any{"number": 42})
	if res := h.do(token, "GET", "/github/repos/"+repo+"/pulls/42", nil); res.status != 200 {
		t.Errorf("read: %d", res.status)
	}
	// No approval in manual mode, even when granted.
	h.snaps.snap.(*ghclient.PR).RequestedEver = true
	rtoken, _ := h.newRun("pr-reviewer")
	res = h.do(rtoken, "POST", "/github/repos/"+repo+"/pulls/42/reviews", map[string]any{"event": "APPROVE", "commit_id": head})
	if res.status != 403 || !strings.Contains(res.refused(), "manual") {
		t.Errorf("approval: %d %s", res.status, res.body)
	}
	if len(h.gh.writes()) != 0 {
		t.Error("manual mode wrote to GitHub")
	}
}

// Posting modes are about PRs, as in Python, where the issue agents act in
// every mode.
func TestManualModeIsForPRs(t *testing.T) {
	h := newHarness(t)
	h.Raw().Connections["github"].Settings["posting"] = map[string]any{"default": "manual"}
	h.issue(7, "frank")
	path := "/repos/" + repo + "/issues/7/comments"
	h.gh.on("POST "+path, 201, map[string]any{"id": 1})
	token, _ := h.newRun("tester")
	if res := h.do(token, "POST", "/github"+path, map[string]any{"body": "hi"}); res.status != 201 {
		t.Errorf("an issue comment in manual mode: %d %s", res.status, res.body)
	}
}

func TestCountsSurviveARestart(t *testing.T) {
	h := newHarness(t)
	h.gh.on("POST "+issueComments, 201, map[string]any{"id": 1})
	token, _ := h.newRun("tester") // pr.comment: { max: 2 }
	for i, body := range []string{"one", "two"} {
		if res := h.do(token, "POST", "/github"+issueComments, map[string]any{"body": body}); res.status != 201 {
			t.Fatalf("comment %d: %d %s", i, res.status, res.body)
		}
	}
	h.RestartProxy() // a restart keeps nothing in memory
	res := h.do(token, "POST", "/github"+issueComments, map[string]any{"body": "three"})
	if res.status != 403 || !strings.Contains(res.refused(), "may succeed 2 times") {
		t.Errorf("third: %d %s", res.status, res.body)
	}
}

func TestFailedCallsDoNotCount(t *testing.T) {
	h := newHarness(t)
	h.gh.on("POST "+issueComments, 422, map[string]any{"message": "Validation Failed"})
	token, run := h.newRun("tester")
	for _, body := range []string{"one", "two", "three"} {
		res := h.do(token, "POST", "/github"+issueComments, map[string]any{"body": body})
		if res.status != 422 || !strings.Contains(string(res.body), "Validation Failed") {
			t.Fatalf("got %d %s; want GitHub's answer unchanged", res.status, res.body)
		}
	}
	if e := h.last(run.ID); e.Outcome != core.AuditFailed || e.Status != 422 {
		t.Errorf("audit = %+v", e)
	}
}

func TestSameBodyTwice(t *testing.T) {
	h := newHarness(t)
	h.gh.on("POST "+issueComments, 201, map[string]any{"id": 1})
	token, _ := h.newRun("tester")
	h.do(token, "POST", "/github"+issueComments, map[string]any{"body": "Fixed in abc."})
	// The same text, with a comment that stripping removes, in a rerun on this head.
	token2, _ := h.newRun("tester")
	res := h.do(token2, "POST", "/github"+issueComments, map[string]any{"body": "Fixed in abc.<!-- again -->"})
	if res.status != 403 || !strings.Contains(res.refused(), "already posted") {
		t.Errorf("got %d %s", res.status, res.body)
	}
	if n := len(h.gh.writes()); n != 1 {
		t.Errorf("%d writes", n)
	}
}

func TestBinding(t *testing.T) {
	h := newHarness(t)
	h.gh.on("POST /repos/"+repo+"/issues", 201, map[string]any{"id": 2})
	h.gh.on("GET /repos/"+repo+"/actions/runs/77", 200, map[string]any{"id": 77, "head_sha": head})
	h.gh.on("GET /repos/"+repo+"/actions/runs/78", 200, map[string]any{"id": 78, "head_sha": head2})
	h.gh.on("POST /repos/"+repo+"/actions/runs/77/rerun-failed-jobs", 201, map[string]any{})
	h.gh.on("GET /repos/"+repo+"/issues/comments/5", 200, map[string]any{"issue_url": "https://api.github.com/repos/" + repo + "/issues/42"})
	h.gh.on("GET /repos/"+repo+"/issues/comments/6", 200, map[string]any{"issue_url": "https://api.github.com/repos/" + repo + "/issues/41"})
	h.gh.on("POST /repos/"+repo+"/issues/comments/5/reactions", 201, map[string]any{"id": 3})
	token, _ := h.newRun("tester")
	tests := []struct {
		name, method, path string
		body               any
		status             int
		refuse             string
	}{
		{"a create anywhere in the repo with target: repo", "POST", "/github/repos/" + repo + "/issues", map[string]any{"title": "t", "body": "b"}, 201, ""},
		{"the same in another repo", "POST", "/github/repos/o/other/issues", map[string]any{"title": "t"}, 403, "not this run's repo"},
		{"a CI run at the run's head", "POST", "/github/repos/" + repo + "/actions/runs/77/rerun-failed-jobs", nil, 201, ""},
		{"a CI run at another commit", "POST", "/github/repos/" + repo + "/actions/runs/78/rerun-failed-jobs", nil, 403, "not this run's head"},
		{"a reaction on this PR's comment", "POST", "/github/repos/" + repo + "/issues/comments/5/reactions", map[string]any{"content": "+1"}, 201, ""},
		{"a reaction on another PR's comment", "POST", "/github/repos/" + repo + "/issues/comments/6/reactions", map[string]any{"content": "+1"}, 403, "not this run's subject"},
	}
	for _, tt := range tests {
		res := h.do(token, tt.method, tt.path, tt.body)
		if res.status != tt.status || !strings.Contains(res.refused(), tt.refuse) {
			t.Errorf("%s: got %d %s", tt.name, res.status, res.body)
		}
	}
}

func TestUnknownOutcome(t *testing.T) {
	post := "POST " + issueComments
	list := "GET " + issueComments + "?per_page=100"
	empty := []any{}
	tests := []struct {
		name    string
		listed  bool // the comment is on GitHub after all
		listErr bool // and GitHub cannot be asked
		status  int
		outcome core.AuditOutcome
	}{
		{"it landed", true, false, 201, core.AuditOK},
		{"it did not", false, false, 502, core.AuditFailed},
		{"cannot tell yet", false, true, 502, core.AuditUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := newHarness(t)
			h.gh.restErr[post] = errors.New("timeout")
			token, run := h.newRun("tester")
			mk := markers.Marker{Agent: "tester", Run: run.ID, Call: 1, SHA: head}
			if tt.listed {
				h.gh.on(list, 200, []any{map[string]any{"id": 9, "user": map[string]any{"login": "jgchn"}, "html_url": "https://github.com/c/9", "body": "Done.\n\n" + mk.String()}})
			} else {
				h.gh.on(list, 200, empty)
			}
			if tt.listErr {
				h.gh.restErr[list] = errors.New("down")
			}
			h.gh.on("GET /repos/"+repo+"/pulls/42/comments?per_page=100", 200, empty)
			h.gh.on("GET /repos/"+repo+"/pulls/42/reviews?per_page=100", 200, empty)
			res := h.do(token, "POST", "/github"+issueComments, map[string]any{"body": "Done."})
			e := h.last(run.ID)
			if res.status != tt.status || e.Outcome != tt.outcome {
				t.Fatalf("got %d %s, audit %+v", res.status, res.body, e)
			}
			if tt.listed && e.ResponseID != "9" {
				t.Errorf("audit = %+v", e)
			}
			if !tt.listErr {
				return
			}
			// Before a retry, the unknown call is settled: GitHub answers now, the
			// comment is not there, so the retry goes out.
			delete(h.gh.restErr, list)
			h.gh.on(post, 201, map[string]any{"id": 10})
			delete(h.gh.restErr, post)
			if res := h.do(token, "POST", "/github"+issueComments, map[string]any{"body": "Done."}); res.status != 201 {
				t.Fatalf("retry: %d %s", res.status, res.body)
			}
			if es := h.audit(run.ID); es[0].Outcome != core.AuditFailed || es[1].Outcome != core.AuditOK {
				t.Errorf("audit after the retry: %+v %+v", es[0], es[1])
			}
		})
	}
}

func TestReconcile(t *testing.T) {
	h := newHarness(t)
	_, run := h.newRun("tester")
	landed := markers.Marker{Agent: "tester", Run: run.ID, Call: 1, SHA: head}
	lost := markers.Marker{Agent: "tester", Run: run.ID, Call: 2, SHA: head}
	h.gh.on("GET "+issueComments+"?per_page=100", 200, []any{map[string]any{"id": 9, "user": map[string]any{"login": "jgchn"}, "body": "Done.\n\n" + landed.String()}})
	h.gh.on("GET /repos/"+repo+"/pulls/42/comments?per_page=100", 200, []any{})
	h.gh.on("GET /repos/"+repo+"/pulls/42/reviews?per_page=100", 200, []any{})
	seed := []core.AuditEntry{
		{Action: "pr.comment", Path: "/github" + issueComments, Outcome: core.AuditPending, Marker: landed.String()},
		{Action: "pr.comment", Path: "/github" + issueComments, Outcome: core.AuditUnknown, Marker: lost.String()},
		{Action: "reaction.add", Path: "/github/graphql", Outcome: core.AuditPending},
		{Action: "pr.review", Path: "/github/repos/" + repo + "/pulls/42/reviews", Outcome: core.AuditPending, Marker: "<!-- tester run=1 call=4 -->"},
		{Action: "issue.create", Path: "/github/repos/" + repo + "/issues", Outcome: core.AuditUnknown, Marker: markers.Marker{Agent: "tester", Run: run.ID, Call: 5}.String()},
	}
	for i := range seed {
		e := seed[i]
		e.RunID, e.At, e.Agent, e.Subject, e.Method = run.ID, t0, "tester", prKey, "POST"
		if err := h.Store().AppendAudit(ctx, &e); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.ReconcileProxy(); err != nil {
		t.Fatal(err)
	}
	want := []core.AuditOutcome{core.AuditOK, core.AuditFailed, core.AuditFailed, core.AuditFailed, core.AuditUnknown}
	for i, e := range h.audit(run.ID) {
		if e.Outcome != want[i] {
			t.Errorf("entry %d (%s): %s, want %s (%s)", i+1, e.Action, e.Outcome, want[i], e.Reason)
		}
	}
	if e := h.audit(run.ID)[0]; e.ResponseID != "9" {
		t.Errorf("settled entry = %+v", e)
	}
}

func TestReads(t *testing.T) {
	h := newHarness(t)
	h.gh.on("GET /repos/"+repo+"/pulls/42", 200, map[string]any{"number": 42, "title": "x"})
	logs := "GET /repos/" + repo + "/actions/jobs/5/logs"
	token, run := h.newRun("tester")

	res := h.do(token, "GET", "/github/repos/"+repo+"/pulls/42", nil)
	if res.status != 200 || !strings.Contains(string(res.body), `"title":"x"`) {
		t.Errorf("read: %d %s", res.status, res.body)
	}
	if req := h.gh.calls[0].(ghcore.RESTRequest); req.Token != ghcore.TokenRead {
		t.Errorf("read with %s", req.Token)
	}
	if e := h.last(run.ID); e.Action != "pr.read" || e.Outcome != core.AuditOK {
		t.Errorf("audit = %+v", e)
	}

	// Logs redirect to blob storage: followed there without a token, the tail kept.
	log := bytes.Repeat([]byte("a"), 100<<10)
	copy(log[len(log)-5:], "ERROR")
	h.gh.rest[logs] = &ghcore.Response{Status: 302, Header: http.Header{"Location": {"https://productionresultssa0.blob.core.windows.net/logs/5?sig=x"}}}
	h.http = func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" || r.URL.Host != "productionresultssa0.blob.core.windows.net" {
			return nil, errors.New("bad fetch")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/plain"}}, Body: io.NopCloser(bytes.NewReader(log))}, nil
	}
	res = h.do(token, "GET", "/github/repos/"+repo+"/actions/jobs/5/logs", nil)
	if res.status != 200 || len(res.body) != ghapi.LogTail || !bytes.HasSuffix(res.body, []byte("ERROR")) {
		t.Errorf("logs: %d, %d bytes", res.status, len(res.body))
	}
	h.gh.rest[logs] = &ghcore.Response{Status: 302, Header: http.Header{"Location": {"https://evil.example.com/x"}}}
	res = h.do(token, "GET", "/github/repos/"+repo+"/actions/jobs/5/logs", nil)
	if res.status != 403 || !strings.Contains(res.refused(), "https://evil.example.com is not allowed") {
		t.Errorf("redirect elsewhere: %d %s", res.status, res.body)
	}

	// GitHub pages some lists by repo id; the next page comes back by name, so it
	// takes the same route as this one.
	reviews := "/repos/" + repo + "/pulls/42/reviews"
	h.gh.rest["GET "+reviews+"?page=1"] = &ghcore.Response{Status: 200, Body: []byte("[]"), Header: http.Header{
		"Link": {`<https://api.github.com/repositories/999/pulls/42/reviews?page=2>; rel="next"`}}}
	h.gh.on("GET "+reviews+"?page=2", 200, []any{})
	res = h.do(token, "GET", "/github"+reviews+"?page=1", nil)
	if want := `</github` + reviews + `?page=2>; rel="next"`; res.header.Get("Link") != want {
		t.Errorf("Link = %q; want %q", res.header.Get("Link"), want)
	}
	if res = h.do(token, "GET", "/github"+reviews+"?page=2", nil); res.status != 200 {
		t.Errorf("next page: %d %s", res.status, res.body)
	}

	// A write path is no read.
	res = h.do(token, "GET", "/github/repos/"+repo+"/issues/42/comments", nil)
	if res.status != 403 {
		t.Errorf("ungranted read: %d %s", res.status, res.body)
	}
}

// An artifact redirects to blob storage like a log, but a zip cut to its tail is
// useless: with redirect_body: whole it passes as it is, and over MaxRead it is
// refused, never cut.
func TestWholeRedirectedReads(t *testing.T) {
	h := newHarness(t)
	g := h.Raw().Grant("tester", "github")
	h.Raw().Connections["github"].Actions["actions.artifacts.read"] = raw(t, `
rest: [{ method: GET, path: "/repos/{repo}/actions/artifacts/{id}/zip" }]
redirect_hosts: [productionresultssa8.blob.core.windows.net]
redirect_body: whole
`)
	g.Read = append(g.Read, harness.GrantEntry{Action: "actions.artifacts.read"})
	token, _ := h.newRun("tester")
	h.gh.rest["GET /repos/"+repo+"/actions/artifacts/9/zip"] = &ghcore.Response{Status: 302,
		Header: http.Header{"Location": {"https://productionresultssa8.blob.core.windows.net/a/9.zip?sig=x"}}}
	blob := bytes.Repeat([]byte("z"), 300<<10)
	h.http = func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" || r.URL.Host != "productionresultssa8.blob.core.windows.net" {
			return nil, errors.New("bad fetch")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/zip"}}, Body: io.NopCloser(bytes.NewReader(blob))}, nil
	}
	res := h.do(token, "GET", "/github/repos/"+repo+"/actions/artifacts/9/zip", nil)
	if res.status != 200 || !bytes.Equal(res.body, blob) {
		t.Errorf("artifact: %d, %d of %d bytes", res.status, len(res.body), len(blob))
	}
	blob = make([]byte, ghapi.MaxRead+1)
	res = h.do(token, "GET", "/github/repos/"+repo+"/actions/artifacts/9/zip", nil)
	if res.status != 403 || !strings.Contains(res.refused(), "over the") {
		t.Errorf("an artifact over the cap: %d %s", res.status, res.refused())
	}
}

// /artifact-file reads one file out of an artifact of the run's head, through
// the action that downloads its zip, and refuses another head's or a fork's.
func TestArtifactFile(t *testing.T) {
	h := newHarness(t)
	g := h.Raw().Grant("tester", "github")
	h.Raw().Connections["github"].Actions["actions.artifacts.read"] = raw(t, `
rest: [{ method: GET, path: "/repos/{repo}/actions/artifacts/{id}/zip" }]
redirect_hosts: [productionresultssa8.blob.core.windows.net]
redirect_body: whole
`)
	token, _ := h.newRun("tester")
	const file = "/github/artifact-file?artifact=9&file=out/golden.json"
	wantRefused := func(name string, res result, want string) {
		t.Helper()
		if res.status != 403 || !strings.Contains(res.refused(), want) {
			t.Errorf("%s: %d %s, want %q", name, res.status, res.body, want)
		}
	}
	wantRefused("not granted", h.do(token, "GET", file, nil), "not granted")
	g.Read = append(g.Read, harness.GrantEntry{Action: "actions.artifacts.read"})
	token, run := h.newRun("tester")

	meta := func(head string, headRepo int) {
		h.gh.on("GET /repos/"+repo+"/actions/artifacts/9", 200, map[string]any{"name": "oracle", "expired": false,
			"workflow_run": map[string]any{"id": 7, "head_sha": head, "repository_id": 1, "head_repository_id": headRepo}})
	}
	h.gh.rest["GET /repos/"+repo+"/actions/artifacts/9/zip"] = &ghcore.Response{Status: 302,
		Header: http.Header{"Location": {"https://productionresultssa8.blob.core.windows.net/a/9.zip?sig=x"}}}
	var zipped bytes.Buffer
	zw := zip.NewWriter(&zipped)
	w, _ := zw.Create("out/golden.json")
	io.WriteString(w, `{"steps":[1,2,3]}`)
	zw.Close()
	h.http = func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "" || r.URL.Host != "productionresultssa8.blob.core.windows.net" {
			return nil, errors.New("bad fetch")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(bytes.NewReader(zipped.Bytes()))}, nil
	}

	meta(head, 1)
	res := h.do(token, "GET", file, nil)
	if res.status != 200 || string(res.body) != `{"steps":[1,2,3]}` {
		t.Errorf("the file: %d %s", res.status, res.body)
	}
	if e := h.last(run.ID); e.Action != "actions.artifacts.read" || e.Outcome != core.AuditOK {
		t.Errorf("audit: %+v", e)
	}
	if res := h.do(token, "GET", "/github/artifact-file?artifact=9&file=nope.json", nil); res.status != 404 || !strings.Contains(res.refused(), "has no nope.json") {
		t.Errorf("a missing file: %d %s", res.status, res.body)
	}
	wantRefused("a path out of the zip", h.do(token, "GET", "/github/artifact-file?artifact=9&file=/etc/passwd", nil), "not a path inside the zip")
	wantRefused("no artifact id", h.do(token, "GET", "/github/artifact-file?file=a.json", nil), "want ?artifact=ID")
	meta(strings.Repeat("c", 40), 1)
	wantRefused("another head", h.do(token, "GET", file, nil), "not this run's head")
	meta(head, 2)
	wantRefused("a fork's run", h.do(token, "GET", file, nil), "fork")
}

func TestReadsByNumberAndPublicReads(t *testing.T) {
	h := newHarness(t)
	g := h.Raw().Grant("tester", "github")
	h.Raw().Connections["github"].Actions["public.read"] = raw(t, `
token: public
rest:
  - { method: GET, path: "/repos/{repo}/issues/{number}" }
  - { method: GET, path: "/repos/{repo}/pulls/{number}" }
`)
	g.Read = append(g.Read, harness.GrantEntry{Action: "public.read", Max: 2})
	token, run := h.newRun("tester")
	other := "/github/repos/" + repo + "/pulls/7"
	h.gh.on("GET /repos/"+repo+"/pulls/7", 200, map[string]any{"number": 7})
	h.gh.on("GET /repos/vllm-project/vllm/issues/9", 200, map[string]any{"number": 9})

	// Another number in the run's repo: only with target: repo.
	if res := h.do(token, "GET", other, nil); res.status != 403 || !strings.Contains(res.refused(), "not this run's subject") {
		t.Errorf("another number: %d %s", res.status, res.body)
	}
	g.ReadEntry("pr.read").Target = ghconf.TargetRepo
	if res := h.do(token, "GET", other, nil); res.status != 200 {
		t.Errorf("another number with target: repo: %d %s", res.status, res.body)
	}

	// A public repo: any number, with the public token, counted.
	vllm := "/github/repos/vllm-project/vllm/issues/9"
	if res := h.do(token, "GET", vllm, nil); res.status != 200 {
		t.Fatalf("public read: %d %s", res.status, res.body)
	}
	if req := h.gh.calls[len(h.gh.calls)-1].(ghcore.RESTRequest); req.Token != ghcore.TokenPublic {
		t.Errorf("public read with %s", req.Token)
	}
	if e := h.last(run.ID); e.Action != "public.read" || e.Outcome != core.AuditOK {
		t.Errorf("audit = %+v", e)
	}
	h.do(token, "GET", vllm, nil)
	if res := h.do(token, "GET", vllm, nil); res.status != 403 || !strings.Contains(res.refused(), "2 times per run") {
		t.Errorf("third public read: %d %s", res.status, res.body)
	}

	// Never a watched repo: not the run's own, nor another one, with the public token.
	calls := len(h.gh.calls)
	for _, path := range []string{"/github/repos/" + repo + "/issues/42", "/github/repos/inference-sim/accuracy-dashboard/pulls/3"} {
		if res := h.do(token, "GET", path, nil); res.status != 403 {
			t.Errorf("%s: %d %s", path, res.status, res.body)
		}
	}
	for _, c := range h.gh.calls[calls:] {
		if req, ok := c.(ghcore.RESTRequest); ok && req.Token == ghcore.TokenPublic {
			t.Errorf("a watched repo read with the public token: %+v", req)
		}
	}
	// And never a write.
	if res := h.do(token, "POST", "/github/repos/vllm-project/vllm/issues/9/comments", map[string]any{"body": "x"}); res.status != 403 {
		t.Errorf("write to a public repo: %d %s", res.status, res.body)
	}
}

func TestPush(t *testing.T) {
	h := newHarness(t)
	h.snaps.snap.(*ghclient.PR).AuthorLogin = "jgchn" // pr-fixer's subjects
	h.gh.on("GET /repos/"+repo+"/actions/runs/77", 200, map[string]any{"id": 77, "head_sha": head})
	token, run := h.newRun("pr-fixer")

	res := h.do(token, "POST", "/github"+ghcore.PushPath, ghcore.PushRequest{Commit: "abc"})
	if res.status != 403 || !strings.Contains(res.refused(), "full sha") {
		t.Errorf("short sha: %d %s", res.status, res.body)
	}
	res = h.do(token, "POST", "/github"+ghcore.PushPath, ghcore.PushRequest{Commit: head2, Base: "abc"})
	if res.status != 403 || !strings.Contains(res.refused(), "base must be a full sha") {
		t.Errorf("short base: %d %s", res.status, res.body)
	}
	res = h.do(token, "POST", "/github"+ghcore.PushPath, ghcore.PushRequest{Commit: head2, Base: head})
	if res.status != 403 || !strings.Contains(res.refused(), "takes no branch or base") {
		t.Errorf("pr.push with a base: %d %s", res.status, res.body)
	}
	res = h.do(token, "POST", "/github"+ghcore.PushPath, ghcore.PushRequest{Commit: head2})
	var pr ghcore.PushResult
	if res.status != 200 || json.Unmarshal(res.body, &pr) != nil || pr.Pushed != head2 || len(h.pusher.got) != 1 {
		t.Fatalf("push: %d %s", res.status, res.body)
	}
	if got, _ := h.Store().GetRun(ctx, run.ID); !got.Pushed {
		t.Error("run not marked pushed")
	}
	if e := h.last(run.ID); e.Action != "pr.push" || e.Outcome != core.AuditOK {
		t.Errorf("audit = %+v", e)
	}
	// actions.rerun: once is !run.pushed, read fresh on every call.
	res = h.do(token, "POST", "/github/repos/"+repo+"/actions/runs/77/rerun-failed-jobs", nil)
	if res.status != 403 || !strings.Contains(res.refused(), "scope once does not allow this") {
		t.Errorf("rerun after a push: %d %s", res.status, res.body)
	}
	// The built-in's own refusal reaches the agent with its status.
	h.pusher.err = &ghapi.RefusalError{Status: 409, Reason: "the PR head moved"}
	res = h.do(token, "POST", "/github"+ghcore.PushPath, ghcore.PushRequest{Commit: head2})
	if res.status != 409 || res.refused() != "the PR head moved" {
		t.Errorf("refused push: %d %s", res.status, res.body)
	}
	// Manual mode pushes nothing.
	h.Raw().Connections["github"].Settings["posting"] = map[string]any{"default": "manual"}
	h.pusher.err = nil
	res = h.do(token, "POST", "/github"+ghcore.PushPath, ghcore.PushRequest{Commit: head2})
	if res.status != 403 || !strings.Contains(res.refused(), "manual") || len(h.pusher.got) != 2 {
		t.Errorf("manual push: %d %s", res.status, res.body)
	}
}

// A push goes only to the run's own connection: a second connection listing the
// same repo, with a grant allowing pr.push, still refuses it.
func TestPushOffTheSubjectsConnection(t *testing.T) {
	h := newHarness(t)
	h.snaps.snap.(*ghclient.PR).AuthorLogin = "jgchn"
	b := *h.Raw().Connections["github"]
	h.Raw().Connections["github-b"] = &b
	h.Raw().Agents["pr-fixer"]["github-b"] = &harness.Grant{Act: []harness.GrantEntry{{Action: "pr.push", Target: ghconf.TargetRepo}}}
	h.deps["github-b"] = h.deps["github"]
	h.Discover() // github-b's adapter reports, as on a reload
	token, _ := h.newRun("pr-fixer")

	res := h.do(token, "POST", "/github-b"+ghcore.PushPath, ghcore.PushRequest{Commit: head2})
	if res.status != 403 || !strings.Contains(res.refused(), "own connection") || len(h.pusher.got) != 0 {
		t.Errorf("push on github-b: %d %s, pushed %d", res.status, res.body, len(h.pusher.got))
	}
}

func TestState(t *testing.T) {
	h := newHarness(t)
	token, run := h.newRun("pr-assigner")
	if res := h.do(token, "GET", core.ProxyStatePath, nil); res.status != 404 {
		t.Errorf("empty: %d %s", res.status, res.body)
	}
	res := h.do(token, "PUT", core.ProxyStatePath, map[string]any{"head": head, "value": map[string]any{"skip": true}})
	if res.status != 200 {
		t.Fatalf("put: %d %s", res.status, res.body)
	}
	res = h.do(token, "GET", core.ProxyStatePath+"?head="+head, nil)
	var rec core.StateRecord
	if res.status != 200 || json.Unmarshal(res.body, &rec) != nil || rec.Value["skip"] != true ||
		rec.Subject != prKey || !rec.At.Equal(t0) {
		t.Errorf("get: %d %s", res.status, res.body)
	}
	res = h.do(token, "PUT", core.ProxyStatePath, map[string]any{
		"subject": "github/pr/" + repo + "#7", "head": head, "value": map[string]any{},
	})
	if res.status != 403 || !strings.Contains(res.refused(), "this run's subject") {
		t.Errorf("another subject: %d %s", res.status, res.body)
	}
	if e := h.audit(run.ID); len(e) != 4 || e[1].Action != harness.ActionStateWrite {
		t.Errorf("audit = %+v", e)
	}
	ltoken, _ := h.newRun("tester")
	if res := h.do(ltoken, "GET", core.ProxyStatePath, nil); res.status != 403 || !strings.Contains(res.refused(), "runtime: script") {
		t.Errorf("claude agent: %d %s", res.status, res.body)
	}
}

func TestKeyedState(t *testing.T) {
	h := newHarness(t)
	token, _ := h.newRun("pr-assigner")
	if res := h.do(token, "GET", core.ProxyStatePath+"?key=emails", nil); res.status != 404 {
		t.Errorf("empty: %d %s", res.status, res.body)
	}
	res := h.do(token, "PUT", core.ProxyStatePath, map[string]any{"key": "emails", "value": map[string]any{"a@b.c": "alice"}})
	if res.status != 200 {
		t.Fatalf("put: %d %s", res.status, res.body)
	}
	// Another subject's run of the same agent reads it: the record spans subjects.
	h.snaps.snap = &ghclient.PR{Origin: "github", Repo: repo, Number: 43, AuthorLogin: "someone", HeadSHA: head, State: "open"}
	other, _ := h.newRun("pr-assigner")
	res = h.do(other, "GET", core.ProxyStatePath+"?key=emails", nil)
	var rec core.StateRecord
	if res.status != 200 || json.Unmarshal(res.body, &rec) != nil || rec.Key != "emails" || rec.Value["a@b.c"] != "alice" {
		t.Errorf("get: %d %s", res.status, res.body)
	}
	if res := h.do(other, "GET", core.ProxyStatePath+"?head="+head, nil); res.status != 404 {
		t.Errorf("a keyed record leaked into the subject's: %d %s", res.status, res.body)
	}
	for name, body := range map[string]map[string]any{
		"bad key":      {"key": "a b", "value": map[string]any{}},
		"with a head":  {"key": "emails", "head": head, "value": map[string]any{}},
		"with subject": {"key": "emails", "subject": map[string]any{"Repo": repo, "Number": 7}, "value": map[string]any{}},
	} {
		if res := h.do(other, "PUT", core.ProxyStatePath, body); res.status != 403 {
			t.Errorf("%s: %d %s", name, res.status, res.body)
		}
	}
	if res := h.do(other, "GET", core.ProxyStatePath+"?key=emails&head="+head, nil); res.status != 403 {
		t.Errorf("key and head: %d %s", res.status, res.body)
	}
}
