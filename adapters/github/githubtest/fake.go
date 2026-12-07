// Package githubtest is a fake GitHub, the GitHub adapter's mock connection:
// GitHub's REST and GraphQL API over one repo, in memory, and optionally the
// repo's code as a bare git repo, which it serves over git's smart HTTP. A PR's
// head is then its branch there, so a push moves it. It answers what the
// adapter's Source, API, review delivery, and end actions ask, records every
// call, and refuses what it does not know. The adapter's conformance test, the
// engine's integration tests, and the end-to-end job's fakegithub server
// (cmd/fakegithub) share it.
package githubtest

import (
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/cgi"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapters/github/client"
)

// GitPath is where the fake serves its git remote: a mirror's remote is the
// fake's URL with GitPath, and the repo is at <remote>/<repo>.git.
const GitPath = "/git"

// Options are a fake's repo and clock.
type Options struct {
	Repo  string // owner/name: the one repo it serves
	Owner string // my login: whose writes the fake records as mine
	// Remotes, when set, is a directory holding the repo's bare git repo at
	// <Remotes>/<Repo>.git (see InitRepo). A PR's head is then its branch's tip
	// there; without it, a PR's Head is made up.
	Remotes string
	Now     func() time.Time // nil means time.Now
}

// Fake is the fake GitHub; it is an http.Handler.
type Fake struct {
	o      Options
	re     routes
	git    http.Handler // nil without Remotes
	mu     sync.Mutex
	nextID int64
	nextN  int
	subs   map[int]*Subject
	items  map[int64]*comment // issue and inline comments, by id
	revs   map[int64]*review
	thrs   map[string]*thread
	runs   map[int64]map[string]any // Actions runs, by id
	calls  []Call
}

// Call is one request the fake answered.
type Call struct {
	Method string         `json:"method"`
	Path   string         `json:"path"`
	Auth   string         `json:"auth"`
	Body   map[string]any `json:"body"`
}

// Subject is a PR or an issue.
type Subject struct {
	Number               int
	PR                   bool
	Author, Title, Body  string
	State                string // open or closed
	Branch, Base         string
	Draft                bool
	Assignees, Requested []string
	Timeline             []map[string]any
	Updated, ClosedAt    time.Time
	HeldRuns             []int64
	Association          string
	Conflicting          bool   // a PR's mergeable reads false
	Head                 string // a PR's head without Remotes
}

type comment struct {
	id, review, replyTo int64
	number              int
	inline              bool
	author, body        string
	created             time.Time
	reactions           []map[string]any
}

type review struct {
	id      int64
	number  int
	author  string
	body    string
	state   string
	commit  string
	created time.Time
}

type thread struct {
	id       string
	number   int
	first    int64 // its first comment
	resolved bool
}

// New is an empty fake.
func New(o Options) *Fake {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Remotes != "" {
		o.Remotes = abs(o.Remotes)
	}
	f := &Fake{o: o, re: newRoutes(o.Repo), nextID: 100, nextN: 1,
		subs: map[int]*Subject{}, items: map[int64]*comment{}, revs: map[int64]*review{},
		thrs: map[string]*thread{}, runs: map[int64]map[string]any{}}
	if o.Remotes != "" {
		git, err := exec.LookPath("git")
		if err != nil {
			git = "git" // the remote answers 500 and says why
		}
		f.git = &cgi.Handler{
			Path: git, Args: []string{"http-backend"}, Root: GitPath,
			Env: []string{"GIT_PROJECT_ROOT=" + o.Remotes, "GIT_HTTP_EXPORT_ALL=1", "GIT_CONFIG_COUNT=1",
				"GIT_CONFIG_KEY_0=http.receivepack", "GIT_CONFIG_VALUE_0=true"},
			InheritEnv: []string{"PATH", "HOME"},
		}
	}
	return f
}

// Bare is the repo's bare git repo; "" without Remotes.
func (f *Fake) Bare() string {
	if f.o.Remotes == "" {
		return ""
	}
	return filepath.Join(f.o.Remotes, f.o.Repo+".git")
}

func (f *Fake) id() int64 { f.nextID++; return f.nextID }

// AddPR opens a PR from branch, which must be in the bare repo when there is
// one, and returns its number.
func (f *Fake) AddPR(author, title, body, branch string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addPR(author, title, body, branch, false).Number
}

func (f *Fake) addPR(author, title, body, branch string, draft bool) *Subject {
	s := &Subject{Number: f.nextN, PR: true, Author: author, Title: title, Body: body, State: "open",
		Branch: branch, Base: "main", Draft: draft, Updated: f.o.Now(), Association: "CONTRIBUTOR"}
	sum := sha1.Sum([]byte(fmt.Sprintf("%d %s", s.Number, branch)))
	s.Head = hex.EncodeToString(sum[:])
	f.nextN++
	f.subs[s.Number] = s
	f.head(s)
	return s
}

// AddIssue opens an issue and returns its number.
func (f *Fake) AddIssue(author, title string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &Subject{Number: f.nextN, Author: author, Title: title, Body: "It crashes.", State: "open", Updated: f.o.Now()}
	f.nextN++
	f.subs[s.Number] = s
	return s.Number
}

// Change runs edit on subject n under the lock and bumps its updated_at.
func (f *Fake) Change(n int, edit func(s *Subject)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	edit(f.subs[n])
	f.subs[n].Updated = f.o.Now()
}

// Close closes subject n now.
func (f *Fake) Close(n int) {
	f.Change(n, func(s *Subject) { s.State, s.ClosedAt = "closed", f.o.Now() })
}

// SetConflicting makes PR n conflict with its base or not, as a base that moves
// does: its updated_at stays.
func (f *Fake) SetConflicting(n int, conflicting bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subs[n].Conflicting = conflicting
}

// Subject is a copy of subject n, nil when there is none.
func (f *Fake) Subject(n int) *Subject {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.subs[n]
	if s == nil {
		return nil
	}
	cp := *s
	cp.Assignees, cp.Requested = slices.Clone(s.Assignees), slices.Clone(s.Requested)
	return &cp
}

// RequestReview records a review request of login, as GitHub's timeline does.
func (s *Subject) RequestReview(login string, at time.Time) {
	s.Requested = append(s.Requested, login)
	s.Timeline = append(s.Timeline, map[string]any{"event": "review_requested", "created_at": at.Format(time.RFC3339),
		"requested_reviewer": usr(login), "actor": usr(s.Author)})
}

// HoldRun holds a pull_request Actions run for approval on PR n's head.
func (f *Fake) HoldRun(n int) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.subs[n]
	id := f.id()
	f.runs[id] = map[string]any{"id": id, "name": "CI", "path": ".github/workflows/ci.yml", "workflow_id": 7,
		"event": "pull_request", "status": "completed", "conclusion": "action_required", "head_sha": f.head(s)}
	s.HeldRuns = append(s.HeldRuns, id)
	return id
}

// React adds login's reaction to comment id.
func (f *Fake) React(id int64, login, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.items[id]
	c.reactions = append(c.reactions, map[string]any{"id": f.id(), "user": usr(login), "content": content,
		"created_at": f.o.Now().Format(time.RFC3339)})
}

// AddReview posts a review of mine on PR n at commit, as state (APPROVED,
// say), and returns its id.
func (f *Fake) AddReview(n int, state, commit, body string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	rv := &review{id: f.id(), number: n, author: f.o.Owner, body: body, state: state, commit: commit, created: f.o.Now()}
	f.revs[rv.id] = rv
	f.subs[n].Updated = f.o.Now()
	return rv.id
}

// Head is PR n's head commit.
func (f *Fake) Head(n int) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.head(f.subs[n])
}

// head is the PR's head: its branch tip in the bare repo, where it keeps
// refs/pull/<n>/head on it as GitHub does.
func (f *Fake) head(s *Subject) string {
	if f.o.Remotes == "" {
		return s.Head
	}
	sha := Git(f.Bare(), "rev-parse", "refs/heads/"+s.Branch)
	Git(f.Bare(), "update-ref", fmt.Sprintf("refs/pull/%d/head", s.Number), sha)
	return sha
}

// Resolved reports whether review thread id is resolved.
func (f *Fake) Resolved(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	th := f.thrs[id]
	return th != nil && th.resolved
}

// InlineIDs and CommentIDs are subject n's inline and conversation comments'
// ids.
func (f *Fake) InlineIDs(n int) []int64  { return f.ids(n, true) }
func (f *Fake) CommentIDs(n int) []int64 { return f.ids(n, false) }

func (f *Fake) ids(n int, inline bool) []int64 {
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

// Reviews are PR n's reviews, as GitHub's REST API gives them.
func (f *Fake) Reviews(n int) []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, v := range f.reviewsOf(n) {
		out = append(out, v.(map[string]any))
	}
	return out
}

// Calls are the calls the fake answered, oldest first.
func (f *Fake) Calls() []Call {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// Writes are the calls that change something: all but GETs and GraphQL
// queries.
func (f *Fake) Writes() []Call {
	return slices.DeleteFunc(f.Calls(), func(c Call) bool {
		return c.Method == http.MethodGet || (c.Path == "/graphql" && !isMutation(c.Body))
	})
}

// Reads are the GETs.
func (f *Fake) Reads() []Call {
	return slices.DeleteFunc(f.Calls(), func(c Call) bool { return c.Method != http.MethodGet })
}

func isMutation(body map[string]any) bool {
	q, _ := body["query"].(string)
	return strings.HasPrefix(strings.TrimSpace(q), "mutation")
}

func usr(login string) map[string]any { return map[string]any{"login": login, "type": "User"} }

// Git runs git in dir as alice and returns its trimmed output. It panics when
// git fails: the fake's repo is its own, so a failure is the fake's bug.
func Git(dir string, args ...string) string {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(cmd.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_AUTHOR_NAME=alice", "GIT_AUTHOR_EMAIL=alice@example.com",
		"GIT_COMMITTER_NAME=alice", "GIT_COMMITTER_EMAIL=alice@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		panic(fmt.Sprintf("git %v: %v\n%s", args, err, out))
	}
	return strings.TrimSpace(string(out))
}

// routes are the REST routes, tried in order.
type routes struct {
	list, pull, reviews, review, dismiss, inline, reply, issue, comms, time, assign,
	react, comment, checks, commit, runs, run, approve, request, repo, user, other *regexp.Regexp
	pulls string
}

func newRoutes(repo string) routes {
	r := `^/repos/` + regexp.QuoteMeta(repo)
	re := regexp.MustCompile
	return routes{
		list:    re(r + `/(pulls|issues)$`),
		pull:    re(r + `/pulls/(\d+)$`),
		reviews: re(r + `/pulls/(\d+)/reviews$`),
		review:  re(r + `/pulls/(\d+)/reviews/(\d+)$`),
		dismiss: re(r + `/pulls/(\d+)/reviews/(\d+)/dismissals$`),
		inline:  re(r + `/pulls/(\d+)/comments$`),
		reply:   re(r + `/pulls/(\d+)/comments/(\d+)/replies$`),
		issue:   re(r + `/issues/(\d+)$`),
		comms:   re(r + `/issues/(\d+)/comments$`),
		time:    re(r + `/issues/(\d+)/timeline$`),
		assign:  re(r + `/issues/(\d+)/assignees$`),
		react:   re(r + `/(issues|pulls)/comments/(\d+)/reactions$`),
		comment: re(r + `/(issues|pulls)/comments/(\d+)$`),
		checks:  re(r + `/commits/([0-9a-f]{40})/check-runs$`),
		commit:  re(r + `/commits/([0-9a-f]{40})$`),
		runs:    re(r + `/actions/runs$`),
		run:     re(r + `/actions/runs/(\d+)$`),
		approve: re(r + `/actions/runs/(\d+)/approve$`),
		request: re(r + `/pulls/(\d+)/requested_reviewers$`),
		repo:    re(r + `$`),
		user:    re(`^/users/([\w-]+)$`),
		// A comment on another repo's issue: the alerts and Notify issue.
		other: re(`^/repos/[\w.-]+/[\w.-]+/issues/\d+/comments$`),
		pulls: "/repos/" + repo + "/pulls",
	}
}

func (f *Fake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, GitPath+"/") && f.git != nil {
		f.git.ServeHTTP(w, r)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, _ := io.ReadAll(r.Body)
	var body map[string]any
	if len(raw) > 0 {
		if v, err := rpc.DecodeJSON(raw); err == nil {
			body, _ = v.(map[string]any)
		}
	}
	f.calls = append(f.calls, Call{Method: r.Method, Path: r.URL.Path, Auth: r.Header.Get("Authorization"), Body: body})
	status, v := f.serve(r, body)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func notFound() (int, any) { return http.StatusNotFound, map[string]any{"message": "Not Found"} }

func atoi(s string) int { n, _ := strconv.Atoi(s); return n }

func (f *Fake) serve(r *http.Request, body map[string]any) (int, any) {
	p, q, get, post := r.URL.Path, r.URL.Query(), r.Method == http.MethodGet, r.Method == http.MethodPost
	m := func(re *regexp.Regexp) []string { return re.FindStringSubmatch(p) }
	sub := func(re *regexp.Regexp) *Subject { return f.subs[atoi(m(re)[1])] }
	rt := &f.re
	switch {
	case p == "/graphql":
		return f.graphql(body)
	case get && m(rt.list) != nil:
		since, _ := time.Parse(time.RFC3339, q.Get("since"))
		return f.list(m(rt.list)[1] == "pulls", q.Get("state"), since)
	case get && m(rt.pull) != nil:
		if s := sub(rt.pull); s != nil && s.PR {
			return http.StatusOK, f.pullJSON(s)
		}
		return notFound()
	case post && m(rt.reviews) != nil && sub(rt.reviews) != nil:
		return f.createReview(atoi(m(rt.reviews)[1]), body)
	case get && m(rt.reviews) != nil:
		return http.StatusOK, f.reviewsOf(atoi(m(rt.reviews)[1]))
	case get && m(rt.review) != nil:
		if rv := f.revs[int64(atoi(m(rt.review)[2]))]; rv != nil {
			return http.StatusOK, f.reviewJSON(rv)
		}
		return notFound()
	case r.Method == http.MethodPut && m(rt.dismiss) != nil && f.revs[int64(atoi(m(rt.dismiss)[2]))] != nil:
		rv := f.revs[int64(atoi(m(rt.dismiss)[2]))]
		rv.state = "DISMISSED"
		f.subs[rv.number].Updated = f.o.Now()
		return http.StatusOK, f.reviewJSON(rv)
	case get && m(rt.inline) != nil:
		return http.StatusOK, f.commentsOf(atoi(m(rt.inline)[1]), true)
	case post && m(rt.reply) != nil && f.items[int64(atoi(m(rt.reply)[2]))] != nil:
		n, to := atoi(m(rt.reply)[1]), int64(atoi(m(rt.reply)[2]))
		c := f.addComment(n, true, body["body"])
		c.replyTo, c.review = to, f.items[to].review
		return http.StatusCreated, f.commentJSON(c)
	case get && m(rt.issue) != nil:
		if s := sub(rt.issue); s != nil {
			return http.StatusOK, f.issueJSON(s)
		}
		return notFound()
	case r.Method == http.MethodPatch && m(rt.issue) != nil && sub(rt.issue) != nil:
		s := sub(rt.issue)
		if state, ok := body["state"].(string); ok && state != s.State {
			s.State, s.ClosedAt = state, time.Time{}
			if state == "closed" {
				s.ClosedAt = f.o.Now()
			}
		}
		s.Updated = f.o.Now()
		return http.StatusOK, f.issueJSON(s)
	case get && m(rt.comms) != nil:
		return http.StatusOK, f.commentsOf(atoi(m(rt.comms)[1]), false)
	case post && m(rt.comms) != nil && sub(rt.comms) != nil:
		return http.StatusCreated, f.commentJSON(f.addComment(atoi(m(rt.comms)[1]), false, body["body"]))
	case get && m(rt.time) != nil && sub(rt.time) != nil:
		return http.StatusOK, orEmpty(sub(rt.time).Timeline)
	case post && m(rt.assign) != nil && sub(rt.assign) != nil:
		s := sub(rt.assign)
		as, _ := body["assignees"].([]any)
		for _, a := range as {
			if l, ok := a.(string); ok {
				s.Assignees = append(s.Assignees, l)
			}
		}
		s.Updated = f.o.Now()
		return http.StatusCreated, f.issueJSON(s)
	case get && m(rt.react) != nil:
		if c := f.items[int64(atoi(m(rt.react)[2]))]; c != nil {
			return http.StatusOK, orEmpty(c.reactions)
		}
		return notFound()
	case post && m(rt.react) != nil && f.items[int64(atoi(m(rt.react)[2]))] != nil:
		c := f.items[int64(atoi(m(rt.react)[2]))]
		c.reactions = append(c.reactions, map[string]any{"id": f.id(), "user": usr(f.o.Owner), "content": body["content"]})
		return http.StatusCreated, map[string]any{"content": body["content"]}
	case get && m(rt.comment) != nil:
		if c := f.items[int64(atoi(m(rt.comment)[2]))]; c != nil {
			return http.StatusOK, f.commentJSON(c)
		}
		return notFound()
	case get && m(rt.checks) != nil:
		check := map[string]any{"id": 1, "name": "test", "status": "completed", "conclusion": "success", "check_suite": map[string]any{"id": 1}}
		return http.StatusOK, map[string]any{"total_count": 1, "check_runs": []any{check}}
	case get && m(rt.commit) != nil:
		return http.StatusOK, map[string]any{"sha": m(rt.commit)[1], "author": usr("alice")}
	case get && m(rt.runs) != nil:
		var runs []any
		for _, id := range slices.Sorted(maps.Keys(f.runs)) {
			if f.runs[id]["head_sha"] == q.Get("head_sha") {
				runs = append(runs, f.runs[id])
			}
		}
		return http.StatusOK, map[string]any{"total_count": len(runs), "workflow_runs": orEmpty(runs)}
	case get && m(rt.run) != nil:
		if run := f.runs[int64(atoi(m(rt.run)[1]))]; run != nil {
			return http.StatusOK, run
		}
		return notFound()
	case post && m(rt.approve) != nil && f.runs[int64(atoi(m(rt.approve)[1]))] != nil:
		f.runs[int64(atoi(m(rt.approve)[1]))]["conclusion"] = nil
		return http.StatusCreated, map[string]any{}
	case post && m(rt.request) != nil && sub(rt.request) != nil:
		s := sub(rt.request)
		s.RequestReview(f.o.Owner, f.o.Now())
		s.Updated = f.o.Now()
		return http.StatusCreated, f.pullJSON(s)
	case post && p == rt.pulls:
		title, _ := body["title"].(string)
		text, _ := body["body"].(string)
		head, _ := body["head"].(string)
		s := f.addPR(f.o.Owner, title, text, head, body["draft"] == true)
		return http.StatusCreated, f.pullJSON(s)
	case get && m(rt.repo) != nil:
		return http.StatusOK, map[string]any{"full_name": f.o.Repo, "default_branch": "main", "private": false}
	case get && m(rt.user) != nil:
		return http.StatusOK, map[string]any{"login": m(rt.user)[1], "created_at": "2020-01-01T00:00:00Z"}
	case get && p == "/user/teams":
		return http.StatusOK, []any{}
	case get && p == "/search/issues":
		return http.StatusOK, map[string]any{"total_count": 0, "items": []any{}}
	case post && m(rt.other) != nil:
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

// list is the open or closed subjects, issues and PRs or PRs only, updated
// since since.
func (f *Fake) list(pulls bool, state string, since time.Time) (int, any) {
	if state == "" {
		state = "open"
	}
	var out []any
	for _, n := range slices.Sorted(maps.Keys(f.subs)) {
		s := f.subs[n]
		if (pulls && !s.PR) || s.State != state || s.Updated.Before(since) {
			continue
		}
		it := map[string]any{"number": s.Number, "updated_at": s.Updated.Format(time.RFC3339), "closed_at": closedAt(s)}
		switch {
		case s.PR && pulls:
			it["head"] = map[string]any{"sha": f.head(s)}
		case s.PR:
			it["pull_request"] = map[string]any{"url": "u"} // the issues endpoint gives no head
		}
		out = append(out, it)
	}
	return http.StatusOK, orEmpty(out)
}

func closedAt(s *Subject) any {
	if s.ClosedAt.IsZero() {
		return nil
	}
	return s.ClosedAt.Format(time.RFC3339)
}

func (f *Fake) pullJSON(s *Subject) map[string]any {
	var reviewers []any
	for _, l := range s.Requested {
		reviewers = append(reviewers, usr(l))
	}
	repo := f.o.Repo
	return map[string]any{
		"number": s.Number, "node_id": fmt.Sprintf("PR_%d", s.Number), "title": s.Title, "body": s.Body,
		"html_url": fmt.Sprintf("https://github.com/%s/pull/%d", repo, s.Number),
		"user":     usr(s.Author), "state": s.State, "draft": s.Draft, "mergeable": !s.Conflicting, "merged_at": nil,
		"closed_at":             closedAt(s),
		"head":                  map[string]any{"sha": f.head(s), "ref": s.Branch, "repo": map[string]any{"full_name": repo}},
		"base":                  map[string]any{"ref": s.Base, "repo": map[string]any{"full_name": repo, "default_branch": "main"}},
		"requested_reviewers":   orEmpty(reviewers),
		"requested_teams":       []any{},
		"labels":                []any{},
		"author_association":    s.Association,
		"updated_at":            s.Updated.Format(time.RFC3339),
		"additions":             1,
		"deletions":             0,
		"changed_files":         1,
		"maintainer_can_modify": false,
	}
}

func (f *Fake) issueJSON(s *Subject) map[string]any {
	var assignees []any
	for _, l := range s.Assignees {
		assignees = append(assignees, usr(l))
	}
	out := map[string]any{
		"number": s.Number, "node_id": fmt.Sprintf("I_%d", s.Number), "title": s.Title, "body": s.Body,
		"html_url": fmt.Sprintf("https://github.com/%s/issues/%d", f.o.Repo, s.Number),
		"user":     usr(s.Author), "state": s.State, "labels": []any{}, "assignees": orEmpty(assignees),
		"created_at": s.Updated.Format(time.RFC3339), "updated_at": s.Updated.Format(time.RFC3339),
		"closed_at": closedAt(s),
	}
	if s.PR {
		out["pull_request"] = map[string]any{"url": "u"}
	}
	return out
}

func (f *Fake) addComment(n int, inline bool, body any) *comment {
	text, _ := body.(string)
	c := &comment{id: f.id(), number: n, inline: inline, author: f.o.Owner, body: text, created: f.o.Now()}
	f.items[c.id] = c
	f.subs[n].Updated = f.o.Now()
	return c
}

func (f *Fake) commentJSON(c *comment) map[string]any {
	counts := map[string]any{"url": "u", "total_count": len(c.reactions)}
	for _, content := range ghclient.ReactionContents {
		counts[content] = 0
	}
	for _, r := range c.reactions {
		if content, ok := r["content"].(string); ok {
			n, _ := counts[content].(int)
			counts[content] = n + 1
		}
	}
	kind := "issues"
	if f.subs[c.number].PR {
		kind = "pulls"
	}
	repo := f.o.Repo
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

func (f *Fake) commentsOf(n int, inline bool) []any {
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
func (f *Fake) createReview(n int, body map[string]any) (int, any) {
	s := f.subs[n]
	event, _ := body["event"].(string)
	commit, _ := body["commit_id"].(string)
	if commit == "" {
		commit = f.head(s)
	}
	text, _ := body["body"].(string)
	rv := &review{id: f.id(), number: n, author: f.o.Owner, body: text, state: reviewStates[event], commit: commit, created: f.o.Now()}
	f.revs[rv.id] = rv
	comments, _ := body["comments"].([]any)
	for _, raw := range comments {
		cm, _ := raw.(map[string]any)
		c := f.addComment(n, true, cm["body"])
		c.review = rv.id
		th := &thread{id: fmt.Sprintf("PRRT_%d", c.id), number: n, first: c.id}
		f.thrs[th.id] = th
	}
	s.Updated = f.o.Now()
	return http.StatusOK, f.reviewJSON(rv)
}

func (f *Fake) reviewJSON(rv *review) map[string]any {
	out := map[string]any{
		"id": rv.id, "node_id": fmt.Sprintf("PRR_%d", rv.id), "user": usr(rv.author), "body": rv.body,
		"state": rv.state, "commit_id": rv.commit,
		"html_url": fmt.Sprintf("https://github.com/%s/pull/%d#pullrequestreview-%d", f.o.Repo, rv.number, rv.id),
	}
	if rv.state != "PENDING" {
		out["submitted_at"] = rv.created.Format(time.RFC3339)
	}
	return out
}

func (f *Fake) reviewsOf(n int) []any {
	out := []any{}
	for _, id := range slices.Sorted(maps.Keys(f.revs)) {
		if rv := f.revs[id]; rv.number == n {
			out = append(out, f.reviewJSON(rv))
		}
	}
	return out
}

// graphql answers the documents the adapter sends: a node's type and parent, a
// thread's first comment (scope own), a PR's threads and approvals (scope
// when-green), and resolveReviewThread.
func (f *Fake) graphql(body map[string]any) (int, any) {
	q, _ := body["query"].(string)
	vars, _ := body["variables"].(map[string]any)
	id, _ := vars["id"].(string)
	data := func(v any) (int, any) { return http.StatusOK, map[string]any{"data": v} }
	fail := func(msg string) (int, any) {
		return http.StatusOK, map[string]any{"errors": []any{map[string]any{"message": msg}}}
	}
	switch {
	case strings.Contains(q, "resolveReviewThread"):
		input, _ := vars["input"].(map[string]any)
		if tid, _ := input["threadId"].(string); tid != "" {
			id = tid
		}
		th := f.thrs[id]
		if th == nil {
			return fail("no such thread " + id)
		}
		th.resolved = true
		f.subs[th.number].Updated = f.o.Now()
		return data(map[string]any{"resolveReviewThread": map[string]any{"thread": map[string]any{"isResolved": true}}})
	case strings.Contains(q, "__typename"):
		return data(map[string]any{"node": f.nodeType(id)})
	case strings.Contains(q, "... on PullRequestReviewThread"):
		th := f.thrs[id]
		if th == nil {
			return data(map[string]any{"node": nil})
		}
		return data(map[string]any{"node": map[string]any{"comments": map[string]any{"nodes": []any{f.gqlComment(f.items[th.first])}}}})
	case strings.Contains(q, "reviewThreads") && strings.Contains(q, "headRefOid"):
		n := atoi(strings.TrimPrefix(id, "PR_"))
		s := f.subs[n]
		if s == nil {
			return data(map[string]any{"node": nil})
		}
		var threads, approvals []any
		for _, tid := range slices.Sorted(maps.Keys(f.thrs)) {
			if th := f.thrs[tid]; th.number == n {
				threads = append(threads, map[string]any{"isResolved": th.resolved,
					"comments": map[string]any{"nodes": []any{f.gqlComment(f.items[th.first])}}})
			}
		}
		for _, rid := range slices.Sorted(maps.Keys(f.revs)) {
			if rv := f.revs[rid]; rv.number == n && rv.state == "APPROVED" {
				approvals = append(approvals, map[string]any{"author": map[string]any{"login": rv.author}, "body": rv.body, "commit": map[string]any{"oid": rv.commit}})
			}
		}
		page := map[string]any{"hasNextPage": false, "endCursor": nil}
		return data(map[string]any{"node": map[string]any{
			"headRefOid": f.head(s), "mergeable": "MERGEABLE", "author": map[string]any{"login": s.Author},
			"reviewThreads": map[string]any{"pageInfo": page, "nodes": orEmpty(threads)},
			"reviews":       map[string]any{"pageInfo": page, "nodes": orEmpty(approvals)},
		}})
	}
	return fail("the fake has no answer for this query")
}

func (f *Fake) gqlComment(c *comment) map[string]any {
	var rv any
	if r := f.revs[c.review]; r != nil {
		rv = map[string]any{"body": r.body}
	}
	return map[string]any{"databaseId": c.id, "author": map[string]any{"login": c.author}, "body": c.body, "pullRequestReview": rv}
}

func (f *Fake) nodeType(id string) any {
	repo := map[string]any{"nameWithOwner": f.o.Repo}
	switch {
	case strings.HasPrefix(id, "PRRT_"):
		if th := f.thrs[id]; th != nil {
			return map[string]any{"__typename": "PullRequestReviewThread", "pullRequest": map[string]any{"number": th.number, "repository": repo}}
		}
	case strings.HasPrefix(id, "PR_"):
		if s := f.subs[atoi(strings.TrimPrefix(id, "PR_"))]; s != nil && s.PR {
			return map[string]any{"__typename": "PullRequest", "number": s.Number, "repository": repo}
		}
	}
	return nil
}
