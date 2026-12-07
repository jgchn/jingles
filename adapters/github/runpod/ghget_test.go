package runpod

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

const sha40 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

var repoPath = "repos/" + testRepo

// setRunKind writes a run context of kind on the github connection, which
// watches testRepo, and points $JINGLES_RUN_CONTEXT at it.
func setRunKind(t *testing.T, kind core.SubjectKind) {
	t.Helper()
	path := filepath.Join(t.TempDir(), core.RunContextFile)
	b, _ := json.Marshal(core.RunContext{RunID: 9, Agent: "a", Kind: kind, Subject: core.SubjectKey{Origin: "github", Kind: ghcore.KindPR, ID: testRepo + "#7"},
		Config: map[string]any{"repos": []any{testRepo}}})
	writeFile(t, path, string(b))
	t.Setenv(core.EnvRunContext, path)
}

func TestGhGetSendsAGetWithTheRunToken(t *testing.T) {
	for _, path := range []string{
		repoPath + "/pulls/7",
		"/" + repoPath + "/pulls/7/files?page=2&per_page=100",
		repoPath + "/pulls/7/comments",
		repoPath + "/pulls/7/reviews?per_page=50",
		repoPath + "/issues/7",
		repoPath + "/issues/7/comments?page=1",
		repoPath + "/commits/" + sha40,
		repoPath + "/commits/" + sha40 + "/check-runs",
		repoPath + "/check-runs/71234567890",
		repoPath + "/check-runs/71234567890/annotations?page=2",
		repoPath + "/contents/src/a.go?ref=" + sha40,
		repoPath + "/contents/.github/workflows/ci.yml?ref=" + sha40[:12],
	} {
		t.Run(path, func(t *testing.T) {
			p := newFakeProxy(t)
			setRunKind(t, ghcore.KindPR)
			r := runMain(GhGetMain, path)
			if r.code != 0 || !strings.Contains(r.stdout, `"ok"`) {
				t.Fatalf("%+v", r)
			}
			sent := p.sent()
			if len(sent) != 1 || sent[0].Method != "GET" || len(sent[0].Body) != 0 ||
				sent[0].RawPath != "/github"+"/"+strings.TrimPrefix(path, "/") ||
				sent[0].Auth != "Bearer run-token-value" {
				t.Errorf("sent %+v", sent)
			}
		})
	}
}

func TestGhGetRejectsEverythingElse(t *testing.T) {
	p := newFakeProxy(t)
	setRunKind(t, ghcore.KindPR)
	for _, argv := range [][]string{
		{},
		{repoPath + "/pulls/7", repoPath + "/pulls/8"},
		// Method and body flags in any spelling, alone or alongside a valid path.
		{"-X", "POST", repoPath + "/pulls/7/reviews"},
		{repoPath + "/pulls/7/reviews", "--method=POST"},
		{repoPath + "/pulls/7/reviews", "-f", "body=x"},
		{"-XPOST"}, {"-iXPOST"}, {"-ifbody=x"},
		{"-F", "event=APPROVE"},
		{"--input", "review.json"},
		{"--raw-field=body=x"},
		{"--paginate"},
		// Shapes that are not on the list.
		{"graphql"},
		{repoPath + "/pulls/7/merge"},
		{repoPath + "/pulls/7/reviews/1/events"},
		{repoPath + "/hooks"},
		{repoPath + "/actions/secrets"},
		{repoPath + "/pulls"},
		{repoPath + "/pulls/07"},
		{repoPath + "/commits/main"},
		{repoPath + "/check-runs/1/rerequest"},
		{repoPath + "/check-runs/0"},
		{repoPath + "/contents/a.go"},
		{repoPath + "/contents/a.go?ref=main"},
		{"user"},
		{"https://api.github.com/" + repoPath + "/pulls/7"},
		{"//evil.example/" + repoPath + "/pulls/7"},
		// Traversal and encodings.
		{repoPath + "/contents/../../../user?ref=" + sha40},
		{repoPath + "/contents/a/./b?ref=" + sha40},
		{repoPath + "/pulls/7/../merge"},
		{repoPath + "/contents/a%2F..%2Fb?ref=" + sha40},
		{repoPath + "/contents/%2e%2e/x?ref=" + sha40},
		{repoPath + `/pulls/7\..\merge`},
		{repoPath + "/pulls/7#frag"},
		{repoPath + "/pulls/7 -X POST"},
		// Unwatched repos.
		{"repos/someone/else/pulls/7"},
		{"repos/" + testRepo + "x/pulls/7"},
		// Extra or repeated query keys.
		{repoPath + "/pulls/7?method=POST"},
		{repoPath + "/pulls/7?page=1&page=2"},
		{repoPath + "/pulls/7?page=1&x=2"},
		{repoPath + "/pulls/7?page=-1"},
		{repoPath + "/pulls/7?"},
		{repoPath + "/pulls/7?page=1?x=2"},
		{repoPath + "/contents/a.go?ref=" + sha40 + "&page=1"},
		{repoPath + "/contents/a.go?ref=" + sha40 + "&ref=" + sha40},
		{repoPath + "/commits/" + sha40 + "?ref=" + sha40},
	} {
		if r := runMain(GhGetMain, argv...); r.code != podkit.ExitUsage || !strings.Contains(r.stderr, "usage") {
			t.Errorf("%q: %+v", argv, r)
		}
	}
	if len(p.sent()) != 0 {
		t.Errorf("sent %d requests", len(p.sent()))
	}
}

func TestGhGetHTTPErrorsAndRefusals(t *testing.T) {
	p := newFakeProxy(t)
	setRunKind(t, ghcore.KindPR)
	p.respond = func(recorded) (int, string) { return 404, `{"message":"Not Found"}` }
	if r := runMain(GhGetMain, repoPath+"/pulls/7"); r.code != podkit.ExitFailed || !strings.Contains(r.stdout, "Not Found") ||
		!strings.Contains(r.stderr, "HTTP 404") {
		t.Errorf("404: %+v", r)
	}
	p.respond = refuse(403, "pr.files.read is not in this run's grant")
	if r := runMain(GhGetMain, repoPath+"/pulls/7/files"); r.code != podkit.ExitRefused ||
		!strings.Contains(r.stderr, "refused: pr.files.read is not in this run's grant") || r.stdout != "" {
		t.Errorf("refusal: %+v", r)
	}
}

const upstreamRepo = "vllm-project/vllm"

func TestGhGetIssueRunsReadMore(t *testing.T) {
	for _, path := range []string{
		repoPath + "/issues/7/timeline?per_page=100",
		repoPath + "/issues/comments/71234567890/reactions",
		repoPath + "/commits?path=sim/workload/phased.go&since=2026-11-01T00:00:00Z",
		repoPath + "/pulls?state=closed&per_page=20",
		repoPath + "/contents/CONTRIBUTING.md",
		repoPath + "/contents/docs?ref=main",
		repoPath,
		"search/issues?q=repo:" + testRepo + "+is:issue+phased",
		// Public repos: api-proxy decides whether and how often.
		"repos/" + upstreamRepo + "/contents/vllm/envs.py?ref=v0.11.0",
		"search/code?q=CUDA_LAUNCH_BLOCKING+repo:" + upstreamRepo,
	} {
		p := newFakeProxy(t)
		setRunKind(t, ghcore.KindIssue)
		if r := runMain(GhGetMain, path); r.code != 0 || len(p.sent()) != 1 {
			t.Errorf("%s: %+v", path, r)
		}
	}
}

func TestGhGetSearchesNotScopedToWatchedReposArePublic(t *testing.T) {
	for _, q := range []string{
		"repo:" + testRepo + "+repo:" + upstreamRepo + "+foo", // GitHub ORs repo: qualifiers
		"repo:" + testRepo + "-evil+foo",
		"foo",
	} {
		if reason, public := GhGetCheck("search/code?q="+q, []string{testRepo}, true); reason != "" || public != "search" {
			t.Errorf("%s: %q %q", q, reason, public)
		}
	}
	if reason, public := GhGetCheck("search/code?q=repo:"+strings.ToUpper(testRepo)+"+x", []string{testRepo}, true); reason != "" || public != "" {
		t.Errorf("scoped search: %q %q", reason, public)
	}
	if _, public := GhGetCheck("repos/"+upstreamRepo+"/issues/1", []string{testRepo}, true); public != upstreamRepo {
		t.Errorf("public = %q", public)
	}
}

func TestGhGetPRAgentsKeepTheNarrowList(t *testing.T) {
	p := newFakeProxy(t)
	setRunKind(t, ghcore.KindPR)
	for _, path := range []string{
		repoPath + "/issues/7/timeline", // issue endpoints are for issue runs only
		repoPath + "/commits?path=a.go",
		"repos/" + upstreamRepo + "/contents/a.go?ref=" + sha40,
		"search/code?q=x",
	} {
		if r := runMain(GhGetMain, path); r.code != podkit.ExitUsage {
			t.Errorf("%s: %+v", path, r)
		}
	}
	if len(p.sent()) != 0 {
		t.Error("sent a request")
	}
}

func TestGhGetIssueRunsAreStillRefusedOtherShapes(t *testing.T) {
	p := newFakeProxy(t)
	setRunKind(t, ghcore.KindIssue)
	for _, path := range []string{
		repoPath + "/issues/7/lock",
		repoPath + "/commits?path=a.go&x=1",
		repoPath + "/pulls?state=merged",
		"search/code?q=a%20b",
		"search/code",
		"user/repos",
		"repos/" + upstreamRepo + "/actions/secrets",
	} {
		if r := runMain(GhGetMain, path); r.code != podkit.ExitUsage {
			t.Errorf("%s: %+v", path, r)
		}
	}
	if len(p.sent()) != 0 {
		t.Error("sent a request")
	}
}
