package e2e

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/core"
)

// fakeGitHub is GitHub's REST and GraphQL API over one repo, in memory, with a
// bare git repo as the repo's code: a PR's head is its branch there, so the
// fixer's push moves it. It answers what the engine, api-proxy, the built-ins,
// and the agents ask, records every call, and refuses what it does not know.
type fakeGitHub struct {
	t      *testing.T
	mu     sync.Mutex
	now    func() time.Time
	bare   string // the repo's bare git repo
	nextID int64
	nextN  int
	subs   map[int]*fakeSubject
	items  map[int64]*fakeComment // issue and inline comments, by id
	revs   map[int64]*fakeReview
	thrs   map[string]*fakeThread
	runs   map[int64]map[string]any // Actions runs, by id
	calls  []ghCall
}

type ghCall struct {
	Method, Path, Auth string
	Body               map[string]any
}

type fakeSubject struct {
	number                         int
	pr                             bool
	author, title, body, state     string
	branch, base                   string
	draft                          bool
	assignees, requested, accounts []string
	timeline                       []map[string]any
	updated                        time.Time
	closedAt                       time.Time
	heldRuns                       []int64
	association                    string
}

type fakeComment struct {
	id, review, replyTo int64
	number              int
	inline              bool
	author, body        string
	created             time.Time
	reactions           []map[string]any
}

type fakeReview struct {
	id      int64
	number  int
	author  string
	body    string
	state   string
	commit  string
	created time.Time
}

type fakeThread struct {
	id       string
	number   int
	first    int64 // its first comment
	resolved bool
}

func newFakeGitHub(t *testing.T, bare string, now func() time.Time) *fakeGitHub {
	return &fakeGitHub{t: t, now: now, bare: bare, nextID: 100, nextN: 1,
		subs: map[int]*fakeSubject{}, items: map[int64]*fakeComment{}, revs: map[int64]*fakeReview{},
		thrs: map[string]*fakeThread{}, runs: map[int64]map[string]any{}}
}

func (f *fakeGitHub) id() int64 { f.nextID++; return f.nextID }

// addPR opens a PR from branch, which must be in the bare repo.
func (f *fakeGitHub) addPR(author, title, body, branch string) *fakeSubject {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addPRLocked(author, title, body, branch, false)
}

func (f *fakeGitHub) addPRLocked(author, title, body, branch string, draft bool) *fakeSubject {
	s := &fakeSubject{number: f.nextN, pr: true, author: author, title: title, body: body, state: "open",
		branch: branch, base: "main", draft: draft, updated: f.now(), association: "CONTRIBUTOR"}
	f.nextN++
	f.subs[s.number] = s
	f.head(s)
	return s
}

func (f *fakeGitHub) addIssue(author, title string) *fakeSubject {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &fakeSubject{number: f.nextN, author: author, title: title, body: "It crashes.", state: "open", updated: f.now()}
	f.nextN++
	f.subs[s.number] = s
	return s
}

// change runs edit on a subject under the lock and bumps its updated_at.
func (f *fakeGitHub) change(n int, edit func(s *fakeSubject)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	edit(f.subs[n])
	f.subs[n].updated = f.now()
}

// requestMe records a review request of me, as GitHub's timeline does.
func (s *fakeSubject) requestMe(at time.Time) {
	s.requested = append(s.requested, owner)
	s.timeline = append(s.timeline, map[string]any{"event": "review_requested", "created_at": at.Format(time.RFC3339),
		"requested_reviewer": usr(owner), "actor": usr(s.author)})
}

// holdRun holds a pull_request Actions run for approval on the PR's head.
func (f *fakeGitHub) holdRun(n int) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.subs[n]
	id := f.id()
	f.runs[id] = map[string]any{"id": id, "name": "CI", "path": ".github/workflows/ci.yml", "workflow_id": 7,
		"event": "pull_request", "status": "completed", "conclusion": "action_required", "head_sha": f.head(s)}
	s.heldRuns = append(s.heldRuns, id)
	return id
}

// react adds login's reaction to comment id.
func (f *fakeGitHub) react(id int64, login, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.items[id]
	c.reactions = append(c.reactions, map[string]any{"id": f.id(), "user": usr(login), "content": content,
		"created_at": f.now().Format(time.RFC3339)})
}

// head is the PR's branch tip in the bare repo, and keeps refs/pull/<n>/head on it
// as GitHub does.
func (f *fakeGitHub) head(s *fakeSubject) string {
	sha := git(f.t, f.bare, "rev-parse", "refs/heads/"+s.branch)
	git(f.t, f.bare, "update-ref", fmt.Sprintf("refs/pull/%d/head", s.number), sha)
	return sha
}

func usr(login string) map[string]any { return map[string]any{"login": login, "type": "User"} }

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=alice", "GIT_AUTHOR_EMAIL=alice@example.com",
		"GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// writes are the calls that change something, as "METHOD path".
func (f *fakeGitHub) writes() []ghCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ghCall
	for _, c := range f.calls {
		if c.Method != http.MethodGet && !(c.Method == http.MethodPost && c.Path == "/graphql" && !isMutation(c.Body)) {
			out = append(out, c)
		}
	}
	return out
}

func isMutation(body map[string]any) bool {
	q, _ := body["query"].(string)
	return strings.HasPrefix(strings.TrimSpace(q), "mutation")
}

// The REST routes, tried in order.
var (
	reRepo       = `^/repos/` + regexp.QuoteMeta(repo)
	routeList    = regexp.MustCompile(reRepo + `/(pulls|issues)$`)
	routePull    = regexp.MustCompile(reRepo + `/pulls/(\d+)$`)
	routeReviews = regexp.MustCompile(reRepo + `/pulls/(\d+)/reviews$`)
	routeReview  = regexp.MustCompile(reRepo + `/pulls/(\d+)/reviews/(\d+)$`)
	routeInline  = regexp.MustCompile(reRepo + `/pulls/(\d+)/comments$`)
	routeReply   = regexp.MustCompile(reRepo + `/pulls/(\d+)/comments/(\d+)/replies$`)
	routeIssue   = regexp.MustCompile(reRepo + `/issues/(\d+)$`)
	routeComms   = regexp.MustCompile(reRepo + `/issues/(\d+)/comments$`)
	routeTime    = regexp.MustCompile(reRepo + `/issues/(\d+)/timeline$`)
	routeAssign  = regexp.MustCompile(reRepo + `/issues/(\d+)/assignees$`)
	routeReact   = regexp.MustCompile(reRepo + `/(issues|pulls)/comments/(\d+)/reactions$`)
	routeComment = regexp.MustCompile(reRepo + `/(issues|pulls)/comments/(\d+)$`)
	routeChecks  = regexp.MustCompile(reRepo + `/commits/([0-9a-f]{40})/check-runs$`)
	routeCommit  = regexp.MustCompile(reRepo + `/commits/([0-9a-f]{40})$`)
	routeRuns    = regexp.MustCompile(reRepo + `/actions/runs$`)
	routeRun     = regexp.MustCompile(reRepo + `/actions/runs/(\d+)$`)
	routeApprove = regexp.MustCompile(reRepo + `/actions/runs/(\d+)/approve$`)
	routeRequest = regexp.MustCompile(reRepo + `/pulls/(\d+)/requested_reviewers$`)
	routeRepo    = regexp.MustCompile(reRepo + `$`)
	routeUser    = regexp.MustCompile(`^/users/([\w-]+)$`)
	routeAlerts  = regexp.MustCompile(`^/repos/` + regexp.QuoteMeta(alertRepo) + `/issues/1/comments$`)
)

func (f *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	if len(raw) > 0 {
		if v, err := core.DecodeJSON(raw); err == nil {
			body, _ = v.(map[string]any)
		}
	}
	f.calls = append(f.calls, ghCall{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body})
	status, v := f.serve(r, body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func notFound() (int, any) { return http.StatusNotFound, map[string]any{"message": "Not Found"} }

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func (f *fakeGitHub) serve(r *http.Request, body map[string]any) (int, any) {
	p, q, get := r.URL.Path, r.URL.Query(), r.Method == http.MethodGet
	m := func(re *regexp.Regexp) []string { return re.FindStringSubmatch(p) }
	switch {
	case p == "/graphql":
		return f.graphql(body)
	case get && m(routeList) != nil:
		return f.list(m(routeList)[1] == "pulls", q.Get("state"))
	case get && m(routePull) != nil:
		if s := f.subs[atoi(m(routePull)[1])]; s != nil && s.pr {
			return http.StatusOK, f.pullJSON(s)
		}
		return notFound()
	case r.Method == http.MethodPost && m(routeReviews) != nil:
		return f.createReview(atoi(m(routeReviews)[1]), body)
	case get && m(routeReviews) != nil:
		return http.StatusOK, f.reviewsOf(atoi(m(routeReviews)[1]))
	case get && m(routeReview) != nil:
		if rv := f.revs[int64(atoi(m(routeReview)[2]))]; rv != nil {
			return http.StatusOK, f.reviewJSON(rv)
		}
		return notFound()
	case get && m(routeInline) != nil:
		return http.StatusOK, f.commentsOf(atoi(m(routeInline)[1]), true)
	case r.Method == http.MethodPost && m(routeReply) != nil:
		n, to := atoi(m(routeReply)[1]), int64(atoi(m(routeReply)[2]))
		c := f.addComment(n, true, body["body"])
		c.replyTo, c.review = to, f.items[to].review
		return http.StatusCreated, f.commentJSON(c)
	case get && m(routeIssue) != nil:
		if s := f.subs[atoi(m(routeIssue)[1])]; s != nil {
			return http.StatusOK, f.issueJSON(s)
		}
		return notFound()
	case r.Method == http.MethodPatch && m(routeIssue) != nil:
		s := f.subs[atoi(m(routeIssue)[1])]
		s.state, s.updated = body["state"].(string), f.now()
		return http.StatusOK, f.issueJSON(s)
	case get && m(routeComms) != nil:
		return http.StatusOK, f.commentsOf(atoi(m(routeComms)[1]), false)
	case r.Method == http.MethodPost && m(routeComms) != nil:
		return http.StatusCreated, f.commentJSON(f.addComment(atoi(m(routeComms)[1]), false, body["body"]))
	case get && m(routeTime) != nil:
		return http.StatusOK, orEmpty(f.subs[atoi(m(routeTime)[1])].timeline)
	case r.Method == http.MethodPost && m(routeAssign) != nil:
		s := f.subs[atoi(m(routeAssign)[1])]
		for _, a := range body["assignees"].([]any) {
			s.assignees = append(s.assignees, a.(string))
		}
		s.updated = f.now()
		return http.StatusCreated, f.issueJSON(s)
	case get && m(routeReact) != nil:
		return http.StatusOK, orEmpty(f.items[int64(atoi(m(routeReact)[2]))].reactions)
	case r.Method == http.MethodPost && m(routeReact) != nil:
		c := f.items[int64(atoi(m(routeReact)[2]))]
		c.reactions = append(c.reactions, map[string]any{"id": f.id(), "user": usr(owner), "content": body["content"]})
		return http.StatusCreated, map[string]any{"content": body["content"]}
	case get && m(routeComment) != nil:
		if c := f.items[int64(atoi(m(routeComment)[2]))]; c != nil {
			return http.StatusOK, f.commentJSON(c)
		}
		return notFound()
	case get && m(routeChecks) != nil:
		check := map[string]any{"id": 1, "name": "test", "status": "completed", "conclusion": "success", "check_suite": map[string]any{"id": 1}}
		return http.StatusOK, map[string]any{"total_count": 1, "check_runs": []any{check}}
	case get && m(routeCommit) != nil:
		return http.StatusOK, map[string]any{"sha": m(routeCommit)[1], "author": usr("alice")}
	case get && m(routeRuns) != nil:
		var runs []any
		for _, id := range slices.Sorted(maps.Keys(f.runs)) {
			if f.runs[id]["head_sha"] == q.Get("head_sha") {
				runs = append(runs, f.runs[id])
			}
		}
		return http.StatusOK, map[string]any{"total_count": len(runs), "workflow_runs": orEmpty(runs)}
	case get && m(routeRun) != nil:
		if run := f.runs[int64(atoi(m(routeRun)[1]))]; run != nil {
			return http.StatusOK, run
		}
		return notFound()
	case r.Method == http.MethodPost && m(routeApprove) != nil:
		f.runs[int64(atoi(m(routeApprove)[1]))]["conclusion"] = nil
		return http.StatusCreated, map[string]any{}
	case r.Method == http.MethodPost && m(routeRequest) != nil:
		s := f.subs[atoi(m(routeRequest)[1])]
		s.requestMe(f.now())
		s.updated = f.now()
		return http.StatusCreated, f.pullJSON(s)
	case r.Method == http.MethodPost && p == "/repos/"+repo+"/pulls":
		s := f.addPRLocked(owner, body["title"].(string), body["body"].(string), body["head"].(string), body["draft"] == true)
		return http.StatusCreated, f.pullJSON(s)
	case get && m(routeRepo) != nil:
		return http.StatusOK, map[string]any{"full_name": repo, "default_branch": "main", "private": false}
	case get && m(routeUser) != nil:
		return http.StatusOK, map[string]any{"login": m(routeUser)[1], "created_at": "2020-01-01T00:00:00Z"}
	case get && (p == "/user/teams" || p == "/search/issues"):
		if p == "/search/issues" {
			return http.StatusOK, map[string]any{"total_count": 0, "items": []any{}}
		}
		return http.StatusOK, []any{}
	case r.Method == http.MethodPost && m(routeAlerts) != nil:
		return http.StatusCreated, map[string]any{"id": f.id(), "body": body["body"]}
	}
	return notFound()
}

func orEmpty[T any](l []T) []T {
	if l == nil {
		return []T{}
	}
	return l
}

func (f *fakeGitHub) list(pulls bool, state string) (int, any) {
	if state == "" {
		state = "open"
	}
	var out []any
	for _, n := range slices.Sorted(maps.Keys(f.subs)) {
		s := f.subs[n]
		if (pulls && !s.pr) || (s.state != state) {
			continue
		}
		it := map[string]any{"number": s.number, "updated_at": s.updated.Format(time.RFC3339)}
		if s.pr {
			it["head"] = map[string]any{"sha": f.head(s)}
			if !pulls {
				it["pull_request"] = map[string]any{"url": "u"}
			}
		}
		out = append(out, it)
	}
	return http.StatusOK, orEmpty(out)
}

func (f *fakeGitHub) pullJSON(s *fakeSubject) map[string]any {
	var reviewers []any
	for _, l := range s.requested {
		reviewers = append(reviewers, usr(l))
	}
	out := map[string]any{
		"number": s.number, "node_id": fmt.Sprintf("PR_%d", s.number), "title": s.title, "body": s.body,
		"html_url": fmt.Sprintf("https://github.com/%s/pull/%d", repo, s.number),
		"user":     usr(s.author), "state": s.state, "draft": s.draft, "mergeable": true, "merged_at": nil,
		"head":                  map[string]any{"sha": f.head(s), "ref": s.branch, "repo": map[string]any{"full_name": repo}},
		"base":                  map[string]any{"ref": s.base, "repo": map[string]any{"full_name": repo, "default_branch": "main"}},
		"requested_reviewers":   orEmpty(reviewers),
		"requested_teams":       []any{},
		"labels":                []any{},
		"author_association":    s.association,
		"updated_at":            s.updated.Format(time.RFC3339),
		"additions":             1,
		"deletions":             0,
		"changed_files":         1,
		"maintainer_can_modify": false,
	}
	return out
}

func (f *fakeGitHub) issueJSON(s *fakeSubject) map[string]any {
	var assignees []any
	for _, l := range s.assignees {
		assignees = append(assignees, usr(l))
	}
	out := map[string]any{
		"number": s.number, "node_id": fmt.Sprintf("I_%d", s.number), "title": s.title, "body": s.body,
		"html_url": fmt.Sprintf("https://github.com/%s/issues/%d", repo, s.number),
		"user":     usr(s.author), "state": s.state, "labels": []any{}, "assignees": orEmpty(assignees),
		"created_at": s.updated.Format(time.RFC3339), "updated_at": s.updated.Format(time.RFC3339),
	}
	if s.pr {
		out["pull_request"] = map[string]any{"url": "u"}
	}
	return out
}

func (f *fakeGitHub) addComment(n int, inline bool, body any) *fakeComment {
	text, _ := body.(string)
	c := &fakeComment{id: f.id(), number: n, inline: inline, author: owner, body: text, created: f.now()}
	f.items[c.id] = c
	f.subs[n].updated = f.now()
	return c
}

func (f *fakeGitHub) commentJSON(c *fakeComment) map[string]any {
	counts := map[string]any{"url": "u", "total_count": len(c.reactions)}
	for _, content := range ghclient.ReactionContents {
		counts[content] = 0
	}
	for _, r := range c.reactions {
		counts[r["content"].(string)] = counts[r["content"].(string)].(int) + 1
	}
	kind := "issues"
	if f.subs[c.number].pr {
		kind = "pulls"
	}
	out := map[string]any{
		"id": c.id, "node_id": fmt.Sprintf("C_%d", c.id), "user": usr(c.author), "body": c.body,
		"created_at": c.created.Format(time.RFC3339), "updated_at": c.created.Format(time.RFC3339),
		"html_url":  fmt.Sprintf("https://github.com/%s/%s/%d#c%d", repo, kind, c.number, c.id),
		"issue_url": fmt.Sprintf("https://api.github.com/repos/%s/issues/%d", repo, c.number),
		"reactions": counts,
	}
	if c.inline {
		out["pull_request_url"] = fmt.Sprintf("https://api.github.com/repos/%s/pulls/%d", repo, c.number)
		out["pull_request_review_id"] = c.review
		if c.replyTo != 0 {
			out["in_reply_to_id"] = c.replyTo
		}
	}
	return out
}

func (f *fakeGitHub) commentsOf(n int, inline bool) []any {
	out := []any{}
	for _, id := range slices.Sorted(maps.Keys(f.items)) {
		if c := f.items[id]; c.number == n && c.inline == inline {
			out = append(out, f.commentJSON(c))
		}
	}
	return out
}

var reviewStates = map[string]string{"": "PENDING", "COMMENT": "COMMENTED", "APPROVE": "APPROVED"}

// createReview posts a review and its inline comments, each starting a thread.
func (f *fakeGitHub) createReview(n int, body map[string]any) (int, any) {
	s := f.subs[n]
	event, _ := body["event"].(string)
	commit, _ := body["commit_id"].(string)
	if commit == "" {
		commit = f.head(s)
	}
	text, _ := body["body"].(string)
	rv := &fakeReview{id: f.id(), number: n, author: owner, body: text, state: reviewStates[event], commit: commit, created: f.now()}
	f.revs[rv.id] = rv
	comments, _ := body["comments"].([]any)
	for _, raw := range comments {
		cm := raw.(map[string]any)
		c := f.addComment(n, true, cm["body"])
		c.review = rv.id
		th := &fakeThread{id: fmt.Sprintf("PRRT_%d", c.id), number: n, first: c.id}
		f.thrs[th.id] = th
	}
	s.updated = f.now()
	return http.StatusOK, f.reviewJSON(rv)
}

func (f *fakeGitHub) reviewJSON(rv *fakeReview) map[string]any {
	out := map[string]any{
		"id": rv.id, "node_id": fmt.Sprintf("PRR_%d", rv.id), "user": usr(rv.author), "body": rv.body,
		"state": rv.state, "commit_id": rv.commit,
		"html_url": fmt.Sprintf("https://github.com/%s/pull/%d#pullrequestreview-%d", repo, rv.number, rv.id),
	}
	if rv.state != "PENDING" {
		out["submitted_at"] = rv.created.Format(time.RFC3339)
	}
	return out
}

func (f *fakeGitHub) reviewsOf(n int) []any {
	out := []any{}
	for _, id := range slices.Sorted(maps.Keys(f.revs)) {
		if rv := f.revs[id]; rv.number == n {
			out = append(out, f.reviewJSON(rv))
		}
	}
	return out
}

// graphql answers the documents the engine sends: a node's type and parent, a
// thread's first comment (scope own), a PR's threads and approvals (scope
// when-green), and resolveReviewThread.
func (f *fakeGitHub) graphql(body map[string]any) (int, any) {
	q, _ := body["query"].(string)
	vars, _ := body["variables"].(map[string]any)
	data := func(v any) (int, any) { return http.StatusOK, map[string]any{"data": v} }
	switch {
	case strings.Contains(q, "resolveReviewThread"):
		input, _ := vars["input"].(map[string]any)
		id, _ := input["threadId"].(string)
		if id == "" {
			id, _ = vars["id"].(string)
		}
		th := f.thrs[id]
		if th == nil {
			return http.StatusOK, map[string]any{"errors": []any{map[string]any{"message": "no such thread " + id}}}
		}
		th.resolved = true
		f.subs[th.number].updated = f.now()
		return data(map[string]any{"resolveReviewThread": map[string]any{"thread": map[string]any{"isResolved": true}}})
	case strings.Contains(q, "__typename"):
		return data(map[string]any{"node": f.nodeType(vars["id"].(string))})
	case strings.Contains(q, "... on PullRequestReviewThread"):
		th := f.thrs[vars["id"].(string)]
		return data(map[string]any{"node": map[string]any{"comments": map[string]any{"nodes": []any{f.gqlComment(f.items[th.first])}}}})
	case strings.Contains(q, "reviewThreads") && strings.Contains(q, "headRefOid"):
		n := atoi(strings.TrimPrefix(vars["id"].(string), "PR_"))
		s := f.subs[n]
		var threads, approvals []any
		for _, id := range slices.Sorted(maps.Keys(f.thrs)) {
			if th := f.thrs[id]; th.number == n {
				threads = append(threads, map[string]any{"isResolved": th.resolved,
					"comments": map[string]any{"nodes": []any{f.gqlComment(f.items[th.first])}}})
			}
		}
		for _, id := range slices.Sorted(maps.Keys(f.revs)) {
			if rv := f.revs[id]; rv.number == n && rv.state == "APPROVED" {
				approvals = append(approvals, map[string]any{"author": map[string]any{"login": rv.author}, "body": rv.body, "commit": map[string]any{"oid": rv.commit}})
			}
		}
		page := map[string]any{"hasNextPage": false, "endCursor": nil}
		return data(map[string]any{"node": map[string]any{
			"headRefOid": f.head(s), "mergeable": "MERGEABLE", "author": map[string]any{"login": s.author},
			"reviewThreads": map[string]any{"pageInfo": page, "nodes": orEmpty(threads)},
			"reviews":       map[string]any{"pageInfo": page, "nodes": orEmpty(approvals)},
		}})
	}
	return http.StatusOK, map[string]any{"errors": []any{map[string]any{"message": "the fake has no answer for this query"}}}
}

func (f *fakeGitHub) gqlComment(c *fakeComment) map[string]any {
	var review any
	if rv := f.revs[c.review]; rv != nil {
		review = map[string]any{"body": rv.body}
	}
	return map[string]any{"databaseId": c.id, "author": map[string]any{"login": c.author}, "body": c.body, "pullRequestReview": review}
}

func (f *fakeGitHub) nodeType(id string) any {
	parent := func(n int) map[string]any {
		return map[string]any{"number": n, "repository": map[string]any{"nameWithOwner": repo}}
	}
	switch {
	case strings.HasPrefix(id, "PRRT_"):
		if th := f.thrs[id]; th != nil {
			return map[string]any{"__typename": "PullRequestReviewThread", "pullRequest": parent(th.number)}
		}
	case strings.HasPrefix(id, "PR_"):
		n := atoi(strings.TrimPrefix(id, "PR_"))
		return map[string]any{"__typename": "PullRequest", "number": n, "repository": map[string]any{"nameWithOwner": repo}}
	}
	return nil
}
