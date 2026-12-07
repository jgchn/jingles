package push

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/adapters/github/mirror"
)

const (
	repo   = "inference-sim/inference-sim"
	branch = "feature-7"
	// toolCoauthor is a commit message prcheck X20 refuses.
	toolCoauthor = "Change c.go\n\nCo-authored-by: Claude Opus 5.5 <noreply@anthropic.com>"
)

var ctx = context.Background()

// git runs git for test setup, away from the user's git config.
func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	return gitIn(t, dir, "", args...)
}

func gitIn(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Stdin = strings.NewReader(stdin)
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func commit(t *testing.T, dir, name, text, message string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-qm", message)
	return git(t, dir, "rev-parse", "HEAD")
}

// setup is a stand-in GitHub: a bare origin under remote, the controller's
// mirror of it, the agent's worktree, a fake API, and a store with one run.
type setup struct {
	seed, origin, worktree string
	head                   string // the PR head the run started from
	data                   string
	api                    *fakeAPI
	st                     *adaptertest.Host
	run                    *core.Run
	p                      *Pusher
}

// fakeAPI answers the two reads the pusher makes.
type fakeAPI struct {
	srv        *httptest.Server
	state      string
	head       string
	headRepo   string
	defaultRef string
}

func (f *fakeAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var v any
	switch r.URL.Path {
	case "/repos/" + repo + "/pulls/7":
		v = map[string]any{
			"state": f.state,
			"head":  map[string]any{"sha": f.head, "ref": branch, "repo": map[string]any{"full_name": f.headRepo}},
			"base":  map[string]any{"ref": "main"},
		}
	case "/repos/" + repo:
		v = map[string]any{"default_branch": f.defaultRef}
	default:
		w.WriteHeader(http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newSetup(t *testing.T, kind core.SubjectKind) *setup {
	t.Helper()
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	root := t.TempDir()
	s := &setup{seed: filepath.Join(root, "seed"), origin: filepath.Join(root, "remote", repo+".git"), data: filepath.Join(root, "data")}
	git(t, root, "init", "-q", "-b", "main", s.seed)
	main := commit(t, s.seed, "a.go", "package a\n", "Start")
	git(t, s.seed, "checkout", "-qb", branch)
	s.head = commit(t, s.seed, "b.go", "package b\n", "Add b")
	git(t, root, "clone", "-q", "--bare", s.seed, s.origin)
	git(t, s.origin, "update-ref", "refs/pull/7/head", s.head)

	mirrors := &mirror.Mirrors{DataDir: s.data, Remote: filepath.Join(root, "remote")}
	if err := mirrors.Sync(ctx, repo, ""); err != nil {
		t.Fatal(err)
	}
	// The agent's worktree, checked out from the mirror as the run pod's is.
	s.worktree = filepath.Join(root, "worktree")
	git(t, root, "clone", "-q", mirrors.Dir(repo), s.worktree)
	start := s.head
	if kind == ghcore.KindIssue {
		git(t, s.worktree, "checkout", "-q", "main")
		start = main
	} else {
		git(t, s.worktree, "checkout", "-q", branch)
	}

	s.api = &fakeAPI{state: "open", head: s.head, headRepo: repo, defaultRef: "main"}
	s.api.srv = httptest.NewServer(s.api)
	t.Cleanup(s.api.srv.Close)
	gh, err := ghclient.New(ghclient.Options{Owner: "jgchn", Tokens: ghclient.Tokens{Write: "w", Read: "r"}, BaseURL: s.api.srv.URL,
		Sleep: func(context.Context, time.Duration) error { return nil }})
	if err != nil {
		t.Fatal(err)
	}
	s.st = adaptertest.NewHost()
	agent := "pr-fixer"
	if kind == ghcore.KindIssue {
		agent = "issue-implementer"
	}
	s.run = &core.Run{ID: 1, Agent: agent, Subject: ghclient.Key("github", kind, repo, 7), Trigger: "next",
		Version: start, Status: core.RunRunning, CreatedAt: time.Now()}
	s.st.AddRun(s.run)
	s.p = &Pusher{Host: s.st, GitHub: gh, Mirrors: mirrors, RunsDir: filepath.Join(s.data, "runs"), BranchPattern: func(run *core.Run) *regexp.Regexp {
		return regexp.MustCompile(`jingles/issue-` + strconv.Itoa(ghclient.RefOf(run.Subject).Number))
	}}
	return s
}

// bundle writes what the worktree's HEAD gained over from into the run dir, as
// jingles-push does, and returns HEAD.
func (s *setup) bundle(t *testing.T, from string) string {
	t.Helper()
	dir := filepath.Join(s.data, "runs", strconv.FormatInt(s.run.ID, 10))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	git(t, s.worktree, "bundle", "create", "-q", filepath.Join(dir, ghcore.BundleFile), "HEAD", "^"+from)
	return git(t, s.worktree, "rev-parse", "HEAD")
}

// originRef is where ref points on the origin, or "" when it does not exist.
func (s *setup) originRef(t *testing.T, ref string) string {
	t.Helper()
	return git(t, s.origin, "for-each-ref", "--format=%(objectname)", ref)
}

func (s *setup) push(commit string) (*ghcore.PushResult, error) {
	return s.p.Push(ctx, s.run, ghcore.PushRequest{Commit: commit})
}

// refused checks err is a refusal with status whose reason contains want.
func refused(t *testing.T, err error, status int, want string) {
	t.Helper()
	var re *ghapi.RefusalError
	if !errors.As(err, &re) || re.Status != status || !strings.Contains(re.Reason, want) {
		t.Fatalf("err = %v, want a %d refusal with %q", err, status, want)
	}
}

func TestFastForwardIsPushed(t *testing.T) {
	s := newSetup(t, ghcore.KindPR)
	commit(t, s.worktree, "b.go", "package b // fixed\n", "Fix b\n\nAssisted-by: Claude Code")
	fixed := s.bundle(t, s.head)
	res, err := s.push(fixed)
	if err != nil || res.Pushed != fixed || res.Branch != branch {
		t.Fatalf("Push = %+v, %v", res, err)
	}
	if got := s.originRef(t, "refs/heads/"+branch); got != fixed {
		t.Errorf("origin branch = %s, want %s", got, fixed)
	}
	if refs := git(t, s.p.Mirrors.Dir(repo), "for-each-ref", "refs/jingles/"); refs != "" {
		t.Errorf("temporary refs left: %s", refs)
	}

	// A second push in the same run builds on the head it pushed last.
	entry := &core.AuditEntry{RunID: s.run.ID, Agent: s.run.Agent, Subject: s.run.Subject, Action: "pr.push",
		Method: http.MethodPost, Path: "/github" + ghcore.PushPath, Outcome: core.AuditOK, ResponseID: fixed}
	if err := s.st.AppendAudit(ctx, entry); err != nil {
		t.Fatal(err)
	}
	s.api.head = fixed
	again := commit(t, s.worktree, "c.go", "package c\n", "Add c")
	s.bundle(t, fixed)
	if _, err := s.push(again); err != nil {
		t.Fatalf("second push: %v", err)
	}
	if got := s.originRef(t, "refs/heads/"+branch); got != again {
		t.Errorf("after the second push: %s", got)
	}
}

func TestMergeOfTheBaseBranchIsPushed(t *testing.T) {
	for _, message := range []string{"Add c", toolCoauthor} {
		// Base commits are the repo's already: prcheck reads base..head, so even a
		// base commit that breaks the policy does not stop the push.
		t.Run(message, func(t *testing.T) {
			s := newSetup(t, ghcore.KindPR)
			git(t, s.seed, "checkout", "-q", "main")
			commit(t, s.seed, "c.go", "package c\n", message)
			git(t, s.seed, "push", "-q", s.origin, "main")
			if err := s.p.Mirrors.Sync(ctx, repo, ""); err != nil {
				t.Fatal(err)
			}
			git(t, s.worktree, "fetch", "-q", "origin")
			git(t, s.worktree, "merge", "-q", "--no-edit", "origin/main")
			merged := s.bundle(t, s.head)
			if _, err := s.push(merged); err != nil {
				t.Fatalf("Push: %v", err)
			}
			if got := s.originRef(t, "refs/heads/"+branch); got != merged {
				t.Errorf("origin branch = %s", got)
			}
		})
	}
}

func TestPushIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(t *testing.T, s *setup) string // returns the commit to push
		status int
		want   string
	}{
		{"head moved", func(t *testing.T, s *setup) string {
			s.api.head = strings.Repeat("c", 40)
			return fix(t, s)
		}, http.StatusConflict, "head moved"},
		{"PR closed", func(t *testing.T, s *setup) string {
			s.api.state = "closed"
			return fix(t, s)
		}, http.StatusConflict, "closed"},
		{"non-fast-forward", func(t *testing.T, s *setup) string {
			// I pushed meanwhile; GitHub's PR data lags.
			c := fix(t, s)
			commit(t, s.seed, "d.go", "package d\n", "Add d")
			git(t, s.seed, "push", "-q", s.origin, branch)
			return c
		}, http.StatusConflict, "moved since the check"},
		{"force-pushed back", func(t *testing.T, s *setup) string {
			// Someone force-pushes the branch back to main meanwhile: the fix would
			// still fast-forward it, so only the lease on the checked head stops
			// the push from undoing theirs.
			c := fix(t, s)
			git(t, s.seed, "push", "-q", "--force", s.origin, "main:"+branch)
			return c
		}, http.StatusConflict, "moved since the check"},
		{"fork", func(t *testing.T, s *setup) string {
			s.api.headRepo = "jgchn/fork"
			return fix(t, s)
		}, http.StatusForbidden, "fork"},
		{"bundle does not end at the commit", func(t *testing.T, s *setup) string {
			fix(t, s)
			return strings.Repeat("f", 40)
		}, http.StatusForbidden, "does not end at"},
		{"rewritten history", func(t *testing.T, s *setup) string {
			git(t, s.worktree, "checkout", "-q", "--detach", "origin/main")
			commit(t, s.worktree, "b.go", "package b // rewritten\n", "Rewrite b")
			return s.bundle(t, "origin/main")
		}, http.StatusForbidden, "does not descend"},
		{"tool trailer", func(t *testing.T, s *setup) string {
			commit(t, s.worktree, "b.go", "package b // fixed\n", "Fix b")
			commit(t, s.worktree, "c.go", "package c\n", toolCoauthor)
			return s.bundle(t, s.head)
		}, http.StatusForbidden, "(X20): "},
		{"fsck failure", func(t *testing.T, s *setup) string {
			tree := git(t, s.worktree, "rev-parse", "HEAD^{tree}")
			bad := "tree " + tree + "\nparent " + s.head + "\nauthor no email here 0 +0000\ncommitter t <t@x> 0 +0000\n\nBad\n"
			sha := gitIn(t, s.worktree, bad, "hash-object", "-t", "commit", "-w", "--literally", "--stdin")
			git(t, s.worktree, "reset", "-q", "--soft", sha)
			return s.bundle(t, s.head)
		}, http.StatusForbidden, "does not verify"},
		{"bundle missing", func(t *testing.T, s *setup) string {
			return commit(t, s.worktree, "b.go", "package b // fixed\n", "Fix b")
		}, http.StatusForbidden, "missing"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSetup(t, ghcore.KindPR)
			before := s.originRef(t, "refs/heads/"+branch)
			c := tc.setup(t, s)
			_, err := s.push(c)
			refused(t, err, tc.status, tc.want)
			if tc.name == "force-pushed back" {
				before = git(t, s.origin, "rev-parse", "main")
			}
			if tc.name != "non-fast-forward" {
				if got := s.originRef(t, "refs/heads/"+branch); got != before {
					t.Errorf("origin branch moved to %s", got)
				}
			}
			if refs := git(t, s.p.Mirrors.Dir(repo), "for-each-ref", "refs/jingles/"); refs != "" {
				t.Errorf("temporary refs left: %s", refs)
			}
		})
	}
}

// fix commits one fix in the worktree and bundles it.
func fix(t *testing.T, s *setup) string {
	t.Helper()
	commit(t, s.worktree, "b.go", "package b // fixed\n", "Fix b")
	return s.bundle(t, s.head)
}

func TestCreateRef(t *testing.T) {
	s := newSetup(t, ghcore.KindIssue)
	commit(t, s.worktree, "a.go", "package a\n\n// streamed\n", "Stream phased workloads\n\nAssisted-by: Claude Code")
	c := s.bundle(t, s.run.Version)
	req := ghcore.PushRequest{Commit: c, Branch: "jingles/issue-7", Create: true}
	res, err := s.p.Push(ctx, s.run, req)
	if err != nil || res.Pushed != c || res.Branch != "jingles/issue-7" {
		t.Fatalf("Push = %+v, %v", res, err)
	}
	if got := s.originRef(t, "refs/heads/jingles/issue-7"); got != c {
		t.Errorf("origin branch = %s", got)
	}
	// A retry after the push landed changes nothing.
	if _, err := s.p.Push(ctx, s.run, req); err != nil {
		t.Errorf("retry: %v", err)
	}
}

func TestCreateRefIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name    string
		branch  string
		message string
		before  func(t *testing.T, s *setup)
		status  int
		want    string
	}{
		{name: "branch exists", branch: "jingles/issue-7", before: func(t *testing.T, s *setup) {
			git(t, s.origin, "update-ref", "refs/heads/jingles/issue-7", s.run.Version)
		}, status: http.StatusForbidden, want: "already exists"},
		{name: "pattern", branch: "jingles/issue-8", status: http.StatusForbidden, want: "does not match"},
		{name: "partial match", branch: "jingles/issue-77", status: http.StatusForbidden, want: "does not match"},
		{name: "trailer policy", branch: "jingles/issue-7", message: "Change\n\nCo-authored-by: Claude <c@a.com>",
			status: http.StatusForbidden, want: "trailer policy"},
		{name: "run start left the default branch", branch: "jingles/issue-7", before: func(t *testing.T, s *setup) {
			git(t, s.seed, "checkout", "-q", "--orphan", "fresh")
			commit(t, s.seed, "z.go", "package z\n", "Fresh start")
			git(t, s.seed, "push", "-q", "-f", s.origin, "fresh:main")
		}, status: http.StatusConflict, want: "no longer on main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSetup(t, ghcore.KindIssue)
			message := tc.message
			if message == "" {
				message = "Change a"
			}
			commit(t, s.worktree, "a.go", "package a // changed\n", message)
			c := s.bundle(t, s.run.Version)
			if tc.before != nil {
				tc.before(t, s)
			}
			_, err := s.p.Push(ctx, s.run, ghcore.PushRequest{Commit: c, Branch: tc.branch, Create: true})
			refused(t, err, tc.status, tc.want)
			if tc.name != "branch exists" && s.originRef(t, "refs/heads/"+tc.branch) != "" {
				t.Error("the branch was created")
			}
		})
	}
}

// TestCreateRefFromABaseTheDefaultBranchMovedPast is an issue run, which has no
// version, that built on main before main moved on.
func TestCreateRefFromABaseTheDefaultBranchMovedPast(t *testing.T) {
	for _, tc := range []struct {
		name   string
		base   func(s *setup, start, moved string) string
		status int
		want   string
	}{
		{name: "pushed", base: func(_ *setup, start, _ string) string { return start }},
		{name: "base off the default branch", base: func(s *setup, _, _ string) string { return s.head },
			status: http.StatusConflict, want: "no longer on main"},
		{name: "commit not on the base", base: func(_ *setup, _, moved string) string { return moved },
			status: http.StatusForbidden, want: "does not descend"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newSetup(t, ghcore.KindIssue)
			start := s.run.Version
			s.run.Version = ""
			commit(t, s.worktree, "a.go", "package a // changed\n", "Change a\n\nAssisted-by: Claude Code")
			c := s.bundle(t, start)
			git(t, s.seed, "checkout", "-q", "main")
			moved := commit(t, s.seed, "m.go", "package m\n", "Merge another PR")
			git(t, s.seed, "push", "-q", s.origin, "main")
			_, err := s.p.Push(ctx, s.run, ghcore.PushRequest{Commit: c, Branch: "jingles/issue-7", Create: true, Base: tc.base(s, start, moved)})
			got := s.originRef(t, "refs/heads/jingles/issue-7")
			if tc.status == 0 {
				if err != nil || got != c {
					t.Fatalf("Push = %v, branch at %q, want %s", err, got, c)
				}
				return
			}
			refused(t, err, tc.status, tc.want)
			if got != "" {
				t.Error("the branch was created")
			}
		})
	}
}

func TestCreateRefNeedsAPattern(t *testing.T) {
	s := newSetup(t, ghcore.KindIssue)
	s.p.BranchPattern = nil
	_, err := s.p.Push(ctx, s.run, ghcore.PushRequest{Commit: s.run.Version, Branch: "jingles/issue-7", Create: true})
	refused(t, err, http.StatusForbidden, "no branch pattern")
}

func TestTrailerProblems(t *testing.T) {
	for _, tc := range []struct{ message, problem string }{
		{"Add\n\nBody.\n\nAssisted-by: Claude Code\nSigned-off-by: Ada <a@b.c>\n", ""},
		{"Add a thing\n", ""},
		{"Add\n\nCo-authored-by: Ada P <ada@example.com>\n", ""},
		// Not a trailer block: one line of the last paragraph is not "Key: value".
		{"Add\n\nCo-authored-by: Claude <noreply@anthropic.com>\nand more\n", ""},
		{"Add\n\nCo-Authored-By: Claude <noreply@anthropic.com>\n", "names a tool"},
		{"Add\r\n\r\nco-authored-by: GitHub Copilot <x@y.z>\r\n", "names a tool"},
		{"Add\n\nSigned-off-by: Claude <noreply@anthropic.com>\n", "is not a person"},
		{"Add\n\nSigned-off-by: Ada\n", "is not a person"},
		{"Add\n\nAssisted-by: Claude Code\nAssisted-by: Claude Code\n", "2 Assisted-by lines"},
		{"Add\n\nAssisted-by:\n", "an empty Assisted-by line"},
	} {
		bad := TrailerProblems(tc.message)
		if tc.problem == "" && len(bad) != 0 || tc.problem != "" && (len(bad) != 1 || !strings.Contains(bad[0], tc.problem)) {
			t.Errorf("TrailerProblems(%q) = %q, want %q", tc.message, bad, tc.problem)
		}
	}
}
