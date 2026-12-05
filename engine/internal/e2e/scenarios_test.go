package e2e

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/internal/core"
)

const fixed = "package sim\n\nfunc Route(n int) int { return max(n, 0) }\n"

// The PR loop on my PR: the reviewer asks for a change inline, the fixer pushes
// it and replies, the reviewer resolves its thread and says READY, and I get one
// ready ping.
func TestMyPRLoop(t *testing.T) {
	w := newWorld(t)
	w.branch("fix-route", map[string]string{"route.go": "package sim\n\nfunc Route(n int) int { return n + 0 }\n"})
	pr := w.gh.addPR(owner, "Fix routing", "", "fix-route")
	headA := w.gh.head(pr)
	w.expect("pr-reviewer", 1, plan{
		sh: "jingles-gh api POST /repos/" + repo + "/pulls/1/reviews --input \"$P/r1.json\"",
		files: map[string]any{"r1.json": map[string]any{"event": "COMMENT", "commit_id": headA, "body": "One thing.",
			"comments": []any{map[string]any{"path": "route.go", "line": 3, "body": "Handle negative n."}}}},
		result: "VERDICT: CONTINUE (one finding)",
	})
	w.step() // first sight: green CI opens the hold, and the review runs
	w.wantRuns(1, "pr-reviewer/first_sight/running/")
	finding := w.gh.inlineIDs(1)
	if len(finding) != 1 {
		t.Fatalf("inline comments = %v\n%s", finding, w.logs())
	}
	w.expect("pr-fixer", 1, plan{
		sh: strings.Join([]string{
			`printf '` + strings.ReplaceAll(fixed, "\n", `\n`) + `' >route.go`,
			"jingles-git add route.go",
			`jingles-git commit -m "Route negative n to zero"`,
			"jingles-push",
			fmt.Sprintf("jingles-gh api POST /repos/%s/pulls/1/comments/%d/replies --input \"$P/reply.json\"", repo, finding[0]),
		}, "\n"),
		files:  map[string]any{"reply.json": map[string]any{"body": "Done: negative n routes to zero."}},
		result: "STATUS: CONTINUE (fixed the finding)",
	})
	w.step() // the review ends CONTINUE: the fixer runs, pushes, and replies
	w.wantRuns(1, "pr-reviewer/first_sight/succeeded/CONTINUE", "pr-fixer/next/running/")
	headB := w.gh.head(pr)
	if headB == headA || git(t, w.gh.bare, "show", headB+":route.go") != strings.TrimSpace(fixed) {
		t.Fatalf("the push did not land: head %s\n%s", headB, w.logs())
	}
	w.expect("pr-reviewer", 2, plan{
		sh: strings.Join([]string{
			fmt.Sprintf(`jingles-gh graphql --query 'mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { isResolved } } }' -f id=PRRT_%d`, finding[0]),
			"jingles-gh api POST /repos/" + repo + "/pulls/1/reviews --input \"$P/r2.json\"",
		}, "\n"),
		files:  map[string]any{"r2.json": map[string]any{"event": "COMMENT", "commit_id": headB, "body": "Looks good."}},
		result: "VERDICT: READY (clean)",
	})
	w.step() // the fixer ends CONTINUE; the review of B waits for its CI, which is green
	w.step()
	w.step() // the review ends READY: the ready ping goes out
	runs := w.runs(1)
	if len(runs) != 3 || runs[2] != "pr-reviewer/new_code/succeeded/READY" && runs[2] != "pr-reviewer/next/succeeded/READY" {
		t.Fatalf("runs = %q\n%s", runs, w.logs())
	}

	want := []string{
		"POST /repos/" + repo + "/pulls/1/reviews",
		fmt.Sprintf("POST /repos/%s/pulls/1/comments/%d/replies", repo, finding[0]),
		"POST /graphql resolveReviewThread",
		"POST /repos/" + repo + "/pulls/1/reviews",
		"POST /repos/" + alertRepo + "/issues/1/comments",
	}
	w.wantWrites(want)
	if p := w.pings(); len(p) != 1 || !strings.Contains(p[0], ":white_check_mark: Ready to merge: inference-sim#1 Fix routing") ||
		!strings.Contains(p[0], "https://github.com/"+repo+"/pull/1") {
		t.Errorf("pings = %q", p)
	}
	if !w.gh.thrs[fmt.Sprintf("PRRT_%d", finding[0])].resolved {
		t.Error("the thread is not resolved")
	}
	w.wantAudit(1, "pr-reviewer", "pr.review/ok", "pr.thread.resolve/ok", "pr.review/ok")
	w.wantAudit(1, "pr-fixer", "pr.push/ok", "pr.comment.reply/ok")
}

// Someone else's PR that requested me: the reviewer approves it once CI is
// green, bound to the head, and no ping goes out.
func TestOthersPRApproved(t *testing.T) {
	w := newWorld(t)
	w.branch("docs", map[string]string{"README.md": "# sim\n\nRoutes requests.\n"})
	pr := w.gh.addPR("alice", "Document routing", "", "docs")
	w.gh.change(1, func(s *fakeSubject) { s.requestMe(w.clock.Now()) })
	w.expect("pr-reviewer", 1, plan{
		sh: strings.Join([]string{
			// Outside its grant: refused by api-proxy, and never sent to GitHub.
			"jingles-gh api POST /repos/" + repo + "/issues/1/comments --input \"$P/comment.json\" || true",
			"jingles-gh api POST /repos/" + repo + "/pulls/1/reviews --input \"$P/approve.json\"",
		}, "\n"),
		files: map[string]any{
			"comment.json": map[string]any{"body": "Thanks!"},
			"approve.json": map[string]any{"event": "APPROVE", "commit_id": w.gh.head(pr), "body": "Looks good."},
		},
		result: "VERDICT: READY (clean)",
	})
	w.step()
	w.step()
	w.wantRuns(1, "pr-reviewer/first_sight/succeeded/READY")
	w.wantWrites([]string{"POST /repos/" + repo + "/pulls/1/reviews"})
	if rv := w.gh.reviewsOf(1); len(rv) != 1 || rv[0].(map[string]any)["state"] != "APPROVED" {
		t.Errorf("reviews = %v", rv)
	}
	if p := w.pings(); len(p) != 0 {
		t.Errorf("pings = %q", p)
	}
	w.wantAudit(1, "pr-reviewer", "pr.comment/refused", "pr.approve/ok")
	// 10am in New York is within the 8am slot's catch_up: the digest ran too, read
	// the jingles API, and posted once.
	if d := w.digests.texts; len(d) != 1 || !strings.HasPrefix(d[0], "Jingles, last 24 hours:") {
		t.Errorf("digests = %q", d)
	}
}

// The assigner, a script agent, requests my review on a PR that @-mentions me.
func TestAssignerRequestsMe(t *testing.T) {
	w := newWorld(t)
	w.branch("sched", map[string]string{"route.go": "package sim\n\nfunc Route(n int) int { return 2 * n }\n"})
	w.gh.addPR("alice", "Double the route", "@jgchn could you take a look?", "sched")
	w.step()
	w.step()
	w.wantRuns(1, "pr-assigner/first_sight/succeeded/ASSIGN")
	w.wantWrites([]string{"POST /repos/" + repo + "/pulls/1/requested_reviewers"})
	if got := w.gh.subs[1].requested; !slices.Equal(got, []string{owner}) {
		t.Errorf("requested = %v", got)
	}
	// The request is the reviewer's trigger on the next look, as the next poll's today.
	w.step()
	w.step()
	w.wantRuns(1, "pr-assigner/first_sight/succeeded/ASSIGN", "pr-reviewer/first_request/succeeded/CLOSED")
	// Its caches (commit emails, my reviewed PRs), the request, then the decision.
	w.wantAudit(1, "pr-assigner", "state.write/ok", "state.write/ok", "pr.review.request/ok", "state.write/ok")
	if v, _, err := w.st.GetScriptKey(w.ctx, "pr-assigner", "commit_emails"); err != nil || !strings.Contains(string(v), "alice") {
		t.Errorf("commit email cache = %s, %v", v, err)
	}
}

// The CI approver, in suggest mode, tells me a docs-only PR's held CI looks safe
// and approves nothing.
func TestCIApproverSuggests(t *testing.T) {
	w := newWorld(t)
	w.branch("docs", map[string]string{"README.md": "# sim\n\nRoutes requests.\n"})
	w.gh.addPR("bob", "Document routing", "", "docs")
	w.gh.change(1, func(s *fakeSubject) { s.requestMe(w.clock.Now()) })
	w.gh.holdRun(1)
	w.step()
	w.step()
	w.wantRuns(1, "pr-ci-approver/first_sight/succeeded/LOOKS_SAFE")
	w.wantWrites([]string{"POST /repos/" + alertRepo + "/issues/1/comments"})
	p := w.pings()
	if len(p) != 1 || !strings.Contains(p[0], ":bell: ci_looks_safe (pr-ci-approver) on inference-sim#1 Document routing (@bob): Looks safe:") ||
		!strings.Contains(p[0], "Approve it on GitHub.") {
		t.Errorf("pings = %q", p)
	}
}

// The issue reviewer asks erin whether she would take an issue, erin reacts
// with a thumbs-up, and the reviewer assigns her.
func TestIssueReviewerAsksThenAssigns(t *testing.T) {
	w := newWorld(t)
	w.gh.addIssue("frank", "Crash on negative n")
	w.expect("issue-reviewer", 1, plan{
		sh:     "jingles-gh api POST /repos/" + repo + "/issues/1/comments --input \"$P/ask.json\"",
		files:  map[string]any{"ask.json": map[string]any{"body": "Could I assign this to you, @erin? You wrote `route.go`."}},
		result: "VERDICT: ACTED (asked erin)",
	})
	w.expect("issue-reviewer", 2, plan{
		sh:     "jingles-gh api POST /repos/" + repo + "/issues/1/assignees --input \"$P/assign.json\"",
		files:  map[string]any{"assign.json": map[string]any{"assignees": []any{"erin"}}},
		result: "VERDICT: ACTED (assigned erin)",
	})
	w.step() // first sight: issues.backfill
	w.step()
	w.step()
	w.wantRuns(1, "issue-reviewer/first_sight/succeeded/ACTED") // the ask is held for an answer
	ask := w.gh.commentIDs(1)
	if len(ask) != 1 {
		t.Fatalf("comments = %v", ask)
	}
	w.gh.react(ask[0], "erin", "+1")
	w.step()
	w.step()
	w.wantRuns(1, "issue-reviewer/first_sight/succeeded/ACTED", "issue-reviewer/asked/succeeded/ACTED")
	if got := w.gh.subs[1].assignees; !slices.Equal(got, []string{"erin"}) {
		t.Errorf("assignees = %v", got)
	}
	w.wantWrites([]string{"POST /repos/" + repo + "/issues/1/comments", "POST /repos/" + repo + "/issues/1/assignees"})
	w.wantAudit(1, "issue-reviewer", "issue.comment/ok", "issue.assign/ok")
}

// The implementer, once I'm assigned, pushes a new branch and opens a draft PR
// from it that fixes the issue.
func TestImplementerOpensADraft(t *testing.T) {
	w := newWorld(t)
	w.gh.addIssue("frank", "Crash on negative n")
	w.step()
	w.step() // the issue reviewer's first look: nothing to do
	w.gh.change(1, func(s *fakeSubject) { s.assignees = []string{owner} })
	w.expect("issue-implementer", 1, plan{
		sh: strings.Join([]string{
			`printf '` + strings.ReplaceAll(fixed, "\n", `\n`) + `' >route.go`,
			"jingles-git add route.go",
			`jingles-git commit -m "Route negative n to zero"`,
			"jingles-push --create jingles/issue-1",
			"jingles-gh api POST /repos/" + repo + "/pulls --input \"$P/pr.json\"",
		}, "\n"),
		files: map[string]any{"pr.json": map[string]any{"title": "Route negative n to zero", "head": "jingles/issue-1",
			"base": "main", "draft": true, "body": "Negative n crashed the router.\n\nFixes #1"}},
		result: "STATUS: DONE (opened a draft PR)",
	})
	w.step()
	w.step()
	w.wantRuns(1, "issue-reviewer/first_sight/succeeded/NOTHING", "issue-implementer/assigned/succeeded/DONE")
	draft := w.gh.subs[2]
	if draft == nil || !draft.pr || !draft.draft || draft.branch != "jingles/issue-1" || draft.author != owner {
		t.Fatalf("draft PR = %+v\n%s", draft, w.logs())
	}
	if got := git(t, w.gh.bare, "show", "refs/heads/jingles/issue-1:route.go"); got != strings.TrimSpace(fixed) {
		t.Errorf("the branch has %q", got)
	}
	w.wantWrites([]string{"POST /repos/" + repo + "/pulls"})
	w.wantAudit(1, "issue-implementer", "repo.branch.create/ok", "pr.create/ok")
}

// inlineIDs and commentIDs are a subject's inline and conversation comments' ids.
func (f *fakeGitHub) inlineIDs(n int) []int64  { return f.ids(n, true) }
func (f *fakeGitHub) commentIDs(n int) []int64 { return f.ids(n, false) }

func (f *fakeGitHub) ids(n int, inline bool) []int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []int64
	for _, id := range slices.Sorted(maps.Keys(f.items)) {
		if c := f.items[id]; c.number == n && c.inline == inline {
			out = append(out, id)
		}
	}
	return out
}

// wantWrites checks what reached GitHub besides reads: exactly want, in order,
// each with the token its kind must use, and every body Jingles posted marked.
func (w *world) wantWrites(want []string) {
	w.t.Helper()
	var got []string
	for _, c := range w.gh.writes() {
		what := c.Method + " " + c.Path
		if c.Path == "/graphql" {
			q, _ := c.Body["query"].(string)
			what += " " + strings.Fields(strings.NewReplacer("{", " ", "(", " ").Replace(strings.SplitN(q, "{", 2)[1]))[0]
		}
		got = append(got, what)
		token := "Bearer write-token"
		if strings.HasPrefix(c.Path, "/repos/"+alertRepo+"/") {
			token = "Bearer alerts-token"
		}
		if c.Auth != token {
			w.t.Errorf("%s went with %q, want %q", what, c.Auth, token)
		}
		for _, body := range bodies(c.Body) {
			if !strings.HasPrefix(c.Path, "/repos/"+alertRepo+"/") && !markerRE(body) {
				w.t.Errorf("%s posted an unmarked body: %q", what, body)
			}
		}
	}
	if !slices.Equal(got, want) {
		w.t.Errorf("writes:\n  got  %q\n  want %q", got, want)
	}
	for _, c := range w.gh.reads() {
		if c.Auth != "Bearer read-token" {
			w.t.Errorf("GET %s went with %q, want the read token", c.Path, c.Auth)
		}
	}
}

// bodies are the texts a write posts: body, comments[].body, and message.
func bodies(b map[string]any) []string {
	var out []string
	for _, k := range []string{"body", "message"} {
		if s, ok := b[k].(string); ok {
			out = append(out, s)
		}
	}
	cs, _ := b["comments"].([]any)
	for _, c := range cs {
		if m, ok := c.(map[string]any); ok {
			if s, ok := m["body"].(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func markerRE(body string) bool {
	lines := strings.Split(strings.TrimRight(body, "\n"), "\n")
	last := lines[len(lines)-1]
	return strings.HasPrefix(last, "<!-- ") && strings.Contains(last, " run=") && strings.HasSuffix(last, " -->")
}

// reads are the GETs that reached GitHub, the engine's and the agents' alike.
func (f *fakeGitHub) reads() []ghCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ghCall
	for _, c := range f.calls {
		if c.Method == "GET" {
			out = append(out, c)
		}
	}
	return out
}

// pings are the alert sink's comments on the alert issue.
func (w *world) pings() []string {
	var out []string
	for _, c := range w.gh.writes() {
		if strings.HasPrefix(c.Path, "/repos/"+alertRepo+"/") {
			s, _ := c.Body["body"].(string)
			out = append(out, s)
		}
	}
	return out
}

// wantAudit checks the agent's writes and refusals on the subject, oldest first,
// and that no other agent's call there was refused: each stayed in its grant.
func (w *world) wantAudit(n int, agent string, want ...string) {
	w.t.Helper()
	if got := w.audit(n, agent); !slices.Equal(got, want) {
		w.t.Errorf("%s's audit on #%d:\n  got  %q\n  want %q", agent, n, got, want)
	}
	for _, a := range w.set.Agents {
		if a.Name == agent {
			continue
		}
		for _, e := range w.audit(n, a.Name) {
			if strings.HasSuffix(e, "/"+string(core.AuditRefused)) {
				w.t.Errorf("%s's call was refused: %s", a.Name, e)
			}
		}
	}
}
