package scopetest

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapters/github/enginetest/shipped"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// tester is granted nothing to act on, so every call stops after classification
// and its audit entry names the action the proxy saw.
func withTester(cfg string) string {
	return cfg + "\nagents:\n  tester: { github: { read: [pr.read] } }\n"
}

// Every action of the vocabulary classifies, and calls that look like one but
// are not, or look like two, classify as none.
func TestClassification(t *testing.T) {
	r := "/repos/" + repo
	pr, is := "/repos/"+repo+"/pulls/42", "/repos/"+repo+"/issues/7"
	type call struct {
		name, kind, method, path string
		body                     any
		want                     string // "" for no action
	}
	cases := []call{
		{"pr.read", "pr", "GET", pr, nil, "pr.read"},
		{"pr.files.read", "pr", "GET", pr + "/files?page=2", nil, "pr.files.read"},
		{"inline comments", "pr", "GET", pr + "/comments", nil, "pr.comments.read"},
		{"PR conversation", "pr", "GET", r + "/issues/42/comments", nil, "pr.comments.read"},
		{"reviews", "pr", "GET", pr + "/reviews", nil, "pr.reviews.read"},
		{"one review", "pr", "GET", pr + "/reviews/5", nil, "pr.reviews.read"},
		{"check runs", "pr", "GET", r + "/commits/" + head + "/check-runs", nil, "checks.read"},
		{"annotations", "pr", "GET", r + "/check-runs/99/annotations", nil, "checks.read"},
		{"contents", "pr", "GET", r + "/contents/a/b.go?ref=" + head, nil, "code.read"},
		{"actions runs", "pr", "GET", r + "/actions/runs?head_sha=" + head, nil, "actions.runs.read"},
		{"run jobs", "pr", "GET", r + "/actions/runs/5/jobs", nil, "actions.runs.read"},
		{"job logs", "pr", "GET", r + "/actions/jobs/6/logs", nil, "actions.logs.read"},
		{"run artifacts", "pr", "GET", r + "/actions/runs/5/artifacts", nil, "actions.artifacts.read"},
		{"an artifact", "pr", "GET", r + "/actions/artifacts/9", nil, "actions.artifacts.read"},
		{"an artifact's zip", "pr", "GET", r + "/actions/artifacts/9/zip", nil, "actions.artifacts.read"},
		{"issue", "issue", "GET", is, nil, "issue.read"},
		{"issue comments", "issue", "GET", is + "/comments", nil, "issue.comments.read"},
		{"timeline", "issue", "GET", is + "/timeline", nil, "issue.timeline.read"},
		{"comment reactions", "issue", "GET", r + "/issues/comments/3/reactions", nil, "issue.reactions.read"},
		{"repo", "issue", "GET", r, nil, "repo.read"},
		{"commits", "issue", "GET", r + "/commits?path=a.go", nil, "commits.read"},
		{"a commit", "issue", "GET", r + "/commits/" + head, nil, "commits.read"},
		{"issue list", "issue", "GET", r + "/issues?state=closed", nil, "repo.lists.read"},
		{"PR list", "issue", "GET", r + "/pulls?state=closed", nil, "repo.lists.read"},
		{"search", "issue", "GET", "/search/issues?q=repo:" + repo + "+crash", nil, "search.read"},

		{"review", "pr", "POST", pr + "/reviews", map[string]any{"body": "b"}, "pr.review"},
		{"comment review", "pr", "POST", pr + "/reviews", map[string]any{"event": "COMMENT", "body": "b"}, "pr.review"},
		{"approval", "pr", "POST", pr + "/reviews", map[string]any{"event": "APPROVE", "commit_id": head}, "pr.approve"},
		{"approval without its commit", "pr", "POST", pr + "/reviews", map[string]any{"event": "APPROVE"}, ""},
		{"request changes", "pr", "POST", pr + "/reviews", map[string]any{"event": "REQUEST_CHANGES", "body": "b"}, ""},
		{"submit as approval", "pr", "POST", pr + "/reviews/5/events", map[string]any{"event": "APPROVE"}, ""},
		{"submit as comment", "pr", "POST", pr + "/reviews/5/events", map[string]any{"event": "COMMENT"}, ""},
		{"dismissal", "pr", "PUT", pr + "/reviews/5/dismissals", map[string]any{"message": "m"}, "pr.review.dismiss"},
		{"react inline", "pr", "POST", r + "/pulls/comments/3/reactions", map[string]any{"content": "+1"}, "pr.reaction.add"},
		{"react on a PR comment", "pr", "POST", r + "/issues/comments/3/reactions", map[string]any{"content": "+1"}, "pr.reaction.add"},
		{"react on an issue comment", "issue", "POST", r + "/issues/comments/3/reactions", map[string]any{"content": "+1"}, ""},
		{"reply", "pr", "POST", pr + "/comments/3/replies", map[string]any{"body": "b"}, "pr.comment.reply"},
		{"PR comment", "pr", "POST", r + "/issues/42/comments", map[string]any{"body": "b"}, "pr.comment"},
		{"rerun", "pr", "POST", r + "/actions/runs/5/rerun-failed-jobs", nil, "actions.rerun"},
		{"rerun everything", "pr", "POST", r + "/actions/runs/5/rerun", nil, "actions.rerun.all"},
		{"rerun a job", "pr", "POST", r + "/actions/jobs/9/rerun", nil, "actions.rerun.job"},
		{"merge", "pr", "PUT", pr + "/merge", nil, ""},
		{"PR title", "pr", "PATCH", pr, map[string]any{"title": "t"}, ""},
		{"PR description", "pr", "PATCH", pr, map[string]any{"body": "b"}, "pr.describe"},
		{"PR description and title", "pr", "PATCH", pr, map[string]any{"body": "b", "title": "t"}, ""},
		{"close a PR by its pull", "pr", "PATCH", pr, map[string]any{"state": "closed"}, "pr.close"},
		{"close and describe a PR", "pr", "PATCH", pr, map[string]any{"state": "closed", "body": "b"}, ""},
		{"reopen a PR", "pr", "PATCH", pr, map[string]any{"state": "open"}, ""},

		{"issue comment", "issue", "POST", is + "/comments", map[string]any{"body": "b"}, "issue.comment"},
		{"close", "issue", "PATCH", is, map[string]any{"state": "closed", "state_reason": "completed"}, "issue.close"},
		{"close and retitle", "issue", "PATCH", is, map[string]any{"state": "closed", "title": "t"}, ""},
		{"close a PR", "pr", "PATCH", r + "/issues/42", map[string]any{"state": "closed"}, ""},
		{"reopen", "issue", "PATCH", is, map[string]any{"state": "open"}, "issue.reopen"},
		{"edit", "issue", "PATCH", is, map[string]any{"body": "b"}, ""},
		{"lock", "issue", "PUT", is + "/lock", nil, ""},
		{"label", "issue", "POST", is + "/labels", map[string]any{"labels": []string{"bug"}}, "issue.label"},
		{"assign me", "issue", "POST", is + "/assignees", map[string]any{"assignees": []string{owner}}, "issue.assign.me"},
		{"assign me, any case", "issue", "POST", is + "/assignees", map[string]any{"assignees": []string{"JGChn"}}, "issue.assign.me"},
		{"assign someone", "issue", "POST", is + "/assignees", map[string]any{"assignees": []string{"erin"}}, "issue.assign"},
		{"assign the author", "issue", "POST", is + "/assignees", map[string]any{"assignees": []string{"Frank"}}, "issue.assign.author"},
		{"assign two", "issue", "POST", is + "/assignees", map[string]any{"assignees": []string{owner, "erin"}}, ""},
		{"assign with more", "issue", "POST", is + "/assignees", map[string]any{"assignees": []string{"erin"}, "x": 1}, ""},
		{"unassign", "issue", "DELETE", is + "/assignees", map[string]any{"assignees": []string{owner}}, ""},
		{"new issue", "issue", "POST", r + "/issues", map[string]any{"title": "t"}, "issue.create"},
		{"new PR", "issue", "POST", r + "/pulls", map[string]any{"title": "t"}, "pr.create"},
		{"a ref by API", "issue", "POST", r + "/git/refs", map[string]any{"ref": "refs/heads/x"}, ""},
		{"a branch", "pr", "GET", r + "/git/ref/heads/jingles/issue-4", nil, "branch.read"},
		{"delete a branch", "pr", "DELETE", r + "/git/refs/heads/jingles/issue-4", nil, "repo.branch.delete"},
		{"delete a tag", "pr", "DELETE", r + "/git/refs/tags/v1", nil, ""},
		{"move a branch", "pr", "PATCH", r + "/git/refs/heads/fix", map[string]any{"sha": head}, ""},

		{"a public repo", "issue", "GET", "/repos/vllm-project/vllm/issues/9/comments", nil, "public.read"},
		{"a public repo's code", "issue", "GET", "/repos/vllm-project/vllm/contents/a/b.py", nil, "public.read"},
		{"an unwatched repo", "pr", "GET", "/repos/inference-sim/accuracy-dashboard/pulls/42", nil, "public.read"},
		{"a write to another repo", "issue", "POST", "/repos/vllm-project/vllm/issues/9/comments", map[string]any{"body": "b"}, ""},
		{"a public repo's runs", "pr", "GET", "/repos/vllm-project/vllm/actions/runs", nil, ""},
		{"encoded path", "pr", "GET", r + "/contents/a%2Fb", nil, ""},
		{"dot segment", "pr", "GET", r + "/contents/../secrets", nil, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, withTester)
			if tc.kind == "issue" {
				h.issue("frank")
			}
			token, run := h.run("tester")
			h.do(token, tc.method, tc.path, tc.body)
			if got := h.last(run).Action; got != tc.want {
				t.Errorf("%s %s = %q, want %q", tc.method, tc.path, got, tc.want)
			}
		})
	}

	// GraphQL classifies by field and the declared node's type.
	gql := []struct {
		name, query string
		vars        map[string]any
		want        string
	}{
		{"threads", `query($id: ID!) { node(id: $id) { ... on PullRequest { reviewThreads(first: 100) { nodes { id } } } } }`, map[string]any{"id": "PR_42"}, "pr.threads.read"},
		{"a thread is not a PR", `query($id: ID!) { node(id: $id) { id } }`, map[string]any{"id": "T_1"}, ""},
		{"resolve", `mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { id } } }`, map[string]any{"id": "T_1"}, "pr.thread.resolve"},
		{"unresolve", `mutation($id: ID!) { unresolveReviewThread(input: {threadId: $id}) { thread { id } } }`, map[string]any{"id": "T_1"}, ""},
		{"submit approval", `mutation($id: ID!) { submitPullRequestReview(input: {pullRequestReviewId: $id, event: APPROVE}) { pullRequestReview { id } } }`, map[string]any{"id": "R_1"}, ""},
		{"aliased", `mutation($id: ID!) { a: resolveReviewThread(input: {threadId: $id}) { thread { id } } }`, map[string]any{"id": "T_1"}, ""},
		{"two fields", `mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { id } } addReaction(input: {subjectId: $id, content: THUMBS_UP}) { subject { id } } }`, map[string]any{"id": "T_1"}, ""},
	}
	for _, tc := range gql {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, withTester)
			h.gh.node("PR_42", "PullRequest", prNum)
			h.gh.node("T_1", "PullRequestReviewThread", prNum)
			h.gh.node("R_1", "PullRequestReview", prNum)
			token, run := h.run("tester")
			h.gql(token, tc.query, tc.vars)
			if got := h.last(run).Action; got != tc.want {
				t.Errorf("%s = %q, want %q", tc.name, got, tc.want)
			}
		})
	}

	// The two pushes are built-ins asked for at the push path.
	for _, create := range []bool{false, true} {
		h := newHarness(t, withTester)
		token, run := h.run("tester")
		body := map[string]any{"commit": head2}
		want := "pr.push"
		if create {
			body["create"], body["branch"], want = true, "jingles/issue-42", "repo.branch.create"
		}
		h.do(token, http.MethodPost, "/github"+ghcore.PushPath, body)
		if got := h.last(run).Action; got != want {
			t.Errorf("push (create %v) = %q, want %q", create, got, want)
		}
	}
}

// Every action core.yaml defines has a classification case above, so a new one
// cannot ship untested.
func TestEveryActionIsClassified(t *testing.T) {
	self, err := os.ReadFile("classify_test.go")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(shipped.AgentsDir, "grants", "core.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var core struct {
		Connections map[string]struct {
			Actions map[string]any `yaml:"actions"`
		} `yaml:"connections"`
	}
	if err := yaml.Unmarshal(b, &core); err != nil || len(core.Connections["github"].Actions) == 0 {
		t.Fatalf("core.yaml actions: %v", err)
	}
	for name := range core.Connections["github"].Actions {
		if !strings.Contains(string(self), `"`+name+`"`) {
			t.Errorf("action %s has no classification case", name)
		}
	}
}
