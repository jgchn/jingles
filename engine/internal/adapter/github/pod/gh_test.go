package pod

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/runner"
)

func TestGhAPI(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(core.EnvRunDir, dir)
	review := filepath.Join(dir, "review.json")
	writeFile(t, review, `{"event":"COMMENT","body":"Looks good"}`)
	for _, tc := range []struct {
		args       []string
		method     string
		uri        string
		body       string
		hasBodyHdr bool
	}{
		{[]string{"api", "GET", "/repos/" + testRepo + "/pulls/7"}, "GET", "/github/repos/" + testRepo + "/pulls/7", "", false},
		{[]string{"api", "get", "repos/" + testRepo + "/pulls/7/files?per_page=100"}, "GET", "/github/repos/" + testRepo + "/pulls/7/files?per_page=100", "", false},
		{[]string{"api", "POST", "/repos/" + testRepo + "/pulls/7/reviews", "--input", review}, "POST", "/github/repos/" + testRepo + "/pulls/7/reviews", `{"event":"COMMENT","body":"Looks good"}`, true},
		{[]string{"api", "PATCH", "/repos/" + testRepo + "/issues/7", "--input", "-"}, "PATCH", "/github/repos/" + testRepo + "/issues/7", `{"from":"stdin"}`, true},
		{[]string{"api", "DELETE", "/repos/" + testRepo + "/issues/comments/5/reactions/6"}, "DELETE", "/github/repos/" + testRepo + "/issues/comments/5/reactions/6", "", false},
	} {
		p := newFakeProxy(t)
		r := runMain(ghMain, tc.args...)
		sent := p.sent()
		if r.code != 0 || r.stdout != "{\"ok\":true}\n" || len(sent) != 1 {
			t.Fatalf("%v: %+v", tc.args, r)
		}
		s := sent[0]
		if s.Method != tc.method || s.RawPath != tc.uri || string(s.Body) != tc.body || s.Auth != "Bearer run-token-value" ||
			(s.ContentType == "application/json") != tc.hasBodyHdr {
			t.Errorf("%v: sent %+v", tc.args, s)
		}
	}
}

func TestGhGraphQL(t *testing.T) {
	t.Setenv(core.EnvWorktree, t.TempDir())
	query := filepath.Join(os.Getenv(core.EnvWorktree), "q.graphql")
	writeFile(t, query, "mutation($id:ID!){ resolveReviewThread(input:{threadId:$id}){ thread { id } } }")
	p := newFakeProxy(t)
	r := runMain(ghMain, "graphql", "--query", "@"+query, "-f", "id=PRRT_1", "-F", "n=7", "-F", "draft=false", "-F", "x=null", "-F", "s=word")
	sent := p.sent()
	if r.code != 0 || len(sent) != 1 || sent[0].Method != "POST" || sent[0].RawPath != "/github/graphql" {
		t.Fatalf("%+v %+v", r, sent)
	}
	var body struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	if err := json.Unmarshal(sent[0].Body, &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"id": "PRRT_1", "n": float64(7), "draft": false, "x": nil, "s": "word"}
	if !strings.HasPrefix(body.Query, "mutation($id:ID!)") || !reflect.DeepEqual(body.Variables, want) {
		t.Errorf("body = %+v", body)
	}

	// GraphQL errors come back with 200; they still fail the call.
	p.respond = func(recorded) (int, string) { return 200, `{"data":null,"errors":[{"message":"bad"}]}` }
	if r := runMain(ghMain, "graphql", "--query", "{ viewer { login } }"); r.code != runner.ExitFailed || !strings.Contains(r.stdout, "bad") {
		t.Errorf("errors: %+v", r)
	}
}

func TestGhRefusalsAndHTTPErrors(t *testing.T) {
	p := newFakeProxy(t)
	for _, status := range []int{403, 409} {
		p.respond = refuse(status, "pr.approve: CI is not green")
		r := runMain(ghMain, "api", "POST", "/repos/"+testRepo+"/pulls/7/reviews", "--input", "-")
		if r.code != runner.ExitRefused || r.stderr != "jingles-gh: refused: pr.approve: CI is not green\n" || r.stdout != "" {
			t.Errorf("%d: %+v", status, r)
		}
	}
	p.respond = func(recorded) (int, string) { return 422, `{"message":"Validation Failed"}` }
	if r := runMain(ghMain, "api", "GET", "/repos/"+testRepo+"/pulls/7"); r.code != runner.ExitFailed ||
		!strings.Contains(r.stdout, "Validation Failed") || !strings.Contains(r.stderr, "HTTP 422") {
		t.Errorf("422: %+v", r)
	}
	// GitHub's own 403 is not a refusal.
	p.respond = func(recorded) (int, string) { return 403, `{"message":"rate limited"}` }
	if r := runMain(ghMain, "api", "GET", "/repos/"+testRepo+"/pulls/7"); r.code != runner.ExitFailed {
		t.Errorf("GitHub 403: %+v", r)
	}
}

func TestGhRejectsBadArguments(t *testing.T) {
	p := newFakeProxy(t)
	for _, argv := range [][]string{
		{},
		{"pr", "view"},
		{"api"},
		{"api", "GET"},
		{"api", "HEAD", "/repos/o/r"},
		{"api", "GET", "/repos/o/r", "--input"},
		{"api", "GET", "/repos/o/r", "-f", "x=y"},
		{"api", "POST", "/repos/o/r/issues/1/comments", "--input", "/nonexistent"},
		{"api", "POST", "/repos/o/r/issues/1/comments", "--input", filepath.Join(t.TempDir(), "none")},
		{"api", "GET", "https://api.github.com/repos/o/r"},
		{"api", "GET", "//evil.example/repos/o/r"},
		{"api", "GET", "/repos/o/r/../../builtin/push"},
		{"api", "GET", "/repos/o/r/%2e%2e/x"},
		{"api", "GET", "/repos/o/r/a%2Fb"},
		{"api", "GET", "/repos/o/r\\..\\x"},
		{"api", "GET", "/repos/o/r#x"},
		{"api", "GET", "/repos/o r"},
		{"api", "POST", "/graphql"},
		{"api", "GET", ""},
		{"graphql"},
		{"graphql", "--query"},
		{"graphql", "-f", "a=b"},
		{"graphql", "--query", "{ a }", "--query", "{ b }"},
		{"graphql", "--query", "{ a }", "-f", "a"},
		{"graphql", "--query", "{ a }", "-f", "a=1", "-F", "a=2"},
		{"graphql", "--query", "{ a }", "-f", "1x=1"},
		{"graphql", "--query", "{ a }", "--paginate"},
	} {
		if r := runMain(ghMain, argv...); r.code != runner.ExitUsage || !strings.Contains(r.stderr, "usage") {
			t.Errorf("%q: %+v", argv, r)
		}
	}
	if len(p.sent()) != 0 {
		t.Errorf("sent %d requests", len(p.sent()))
	}
}

func TestGhInputMustBeJSON(t *testing.T) {
	t.Setenv(core.EnvRunDir, t.TempDir())
	path := filepath.Join(os.Getenv(core.EnvRunDir), "body.txt")
	writeFile(t, path, "not json")
	newFakeProxy(t)
	if r := runMain(ghMain, "api", "POST", "/repos/o/r/issues/1/comments", "--input", path); r.code != runner.ExitUsage {
		t.Errorf("%+v", r)
	}
}

// jingles-gh reads only files under the run dir and the worktree, symlinks
// resolved, and never the run token, which api-proxy would echo or audit.
func TestGhReadsOnlyRunFiles(t *testing.T) {
	newFakeProxy(t)
	token := os.Getenv(core.EnvTokenFile)
	writeFile(t, token, `{"token":"run-token-value"}`) // JSON, so only the path check can refuse it
	run, work, other := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv(core.EnvRunDir, run)
	t.Setenv(core.EnvWorktree, work)
	body := `{"body":"hi"}`
	writeFile(t, filepath.Join(run, "ok.json"), body)
	writeFile(t, filepath.Join(work, "q.graphql"), "{ x }")
	writeFile(t, filepath.Join(other, "elsewhere.json"), body)
	link := filepath.Join(run, "link.json")
	if err := os.Symlink(token, link); err != nil {
		t.Fatal(err)
	}
	post := func(file string) []string {
		return []string{"api", "POST", "/repos/o/r/issues/1/comments", "--input", file}
	}
	for _, args := range [][]string{
		post(token),
		post(link),
		post(filepath.Join(other, "elsewhere.json")),
		post(filepath.Join(run, "..", filepath.Base(other), "elsewhere.json")),
		{"graphql", "--query", "@" + token},
		{"graphql", "--query", "{ x }", "-F", "v=@" + token},
		{"graphql", "--query", "{ x }", "-F", "v=@" + link},
	} {
		if _, err := ParseGhArgs(args, strings.NewReader("")); err == nil {
			t.Errorf("%q: read", args)
		}
	}
	// The token's own dir is refused even under the run dir.
	t.Setenv(core.EnvRunDir, filepath.Dir(token))
	if _, err := ParseGhArgs(post(token), strings.NewReader("")); err == nil {
		t.Error("the token file under the run dir: read")
	}
	t.Setenv(core.EnvRunDir, run)
	for _, args := range [][]string{
		post(filepath.Join(run, "ok.json")),
		{"graphql", "--query", "@" + filepath.Join(work, "q.graphql")},
	} {
		if _, err := ParseGhArgs(args, strings.NewReader("")); err != nil {
			t.Errorf("%q: %v", args, err)
		}
	}
}

// A call goes to the run's own connection unless --connection names another.
func TestGhConnection(t *testing.T) {
	for _, tc := range []struct {
		args []string
		uri  string
	}{
		{[]string{"api", "GET", "/repos/" + testRepo + "/pulls/7"}, "/github/repos/" + testRepo + "/pulls/7"},
		{[]string{"--connection", "github-jgchn", "graphql", "--query", "{ viewer { login } }"}, "/github-jgchn/graphql"},
	} {
		p := newFakeProxy(t)
		if r := runMain(ghMain, tc.args...); r.code != 0 || len(p.sent()) != 1 || p.sent()[0].RawPath != tc.uri {
			t.Errorf("%v: %+v %+v", tc.args, r, p.sent())
		}
	}
}
