package runpod

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

const testRepo = "inference-sim/inference-sim"

// result is what a helper's main returned and printed.
type result struct {
	code           int
	stdout, stderr string
}

func runMain(main func(ctx context.Context, args []string, stdout, stderr io.Writer) int, args ...string) result {
	var out, errb bytes.Buffer
	code := main(context.Background(), args, &out, &errb)
	return result{code, out.String(), errb.String()}
}

// gitT runs git with no global or system config and a fixed identity.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// testMirror is a data dir with a mirror of a local repo whose refs/pull/7/head
// is its main branch's tip.
type testMirror struct {
	data, src, mirror, head string
}

func newTestMirror(t *testing.T) testMirror {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir()) // macOS temp dirs sit behind a symlink
	if err != nil {
		t.Fatal(err)
	}
	m := testMirror{data: filepath.Join(root, "data"), src: filepath.Join(root, "src")}
	gitT(t, root, "init", "-q", "-b", "main", m.src)
	writeFile(t, filepath.Join(m.src, "a.go"), "package a\n")
	gitT(t, m.src, "add", ".")
	gitT(t, m.src, "commit", "-qm", "init")
	gitT(t, m.src, "update-ref", "refs/pull/7/head", "HEAD")
	m.mirror = MirrorDir(m.data, testRepo)
	if err := os.MkdirAll(filepath.Dir(m.mirror), 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, root, "clone", "-q", "--mirror", m.src, m.mirror)
	m.head = gitT(t, m.src, "rev-parse", "HEAD")
	return m
}

// worktree prepares PR 7's worktree from the mirror as the engine's runner
// does (a clone without symlinks, at the ref, detached, with the identity for a
// write checkout); engine/adaptertests/e2e checks jingles-git takes the
// runner's own.
func (m testMirror) worktree(t *testing.T, identity bool) (string, string) {
	t.Helper()
	dir := filepath.Join(m.data, "worktrees", testRepo, "7")
	git := func(dir string, args ...string) string {
		t.Helper()
		out, err := podkit.RunGit(dir, args...)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	sha := git("", "--git-dir", m.mirror, "rev-parse", "--verify", "refs/pull/7/head^{commit}")
	git("", "clone", "-q", "-c", "core.symlinks=false", "--no-checkout", m.mirror, dir)
	git(dir, "checkout", "-q", "--detach", sha)
	if identity {
		git(dir, "config", "user.name", "jgchn")
		git(dir, "config", "user.email", "jgchn@users.noreply.github.com")
	}
	return dir, sha
}

// MirrorDir is where the GitHub adapter keeps a repo's mirror.
func MirrorDir(dataDir, repo string) string {
	return filepath.Join(dataDir, "mirrors", repo+".git")
}

// fakeProxy is an api-proxy that records each request and answers with respond.
type fakeProxy struct {
	mu      sync.Mutex
	reqs    []recorded
	respond func(r recorded) (int, string)
}

type recorded struct {
	Method, Path, RawPath, Auth, ContentType string
	Body                                     []byte
}

func newFakeProxy(t *testing.T) *fakeProxy {
	t.Helper()
	p := &fakeProxy{respond: func(recorded) (int, string) { return 200, `{"ok":true}` }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		rec := recorded{Method: r.Method, Path: r.URL.Path, RawPath: r.URL.RequestURI(),
			Auth: r.Header.Get("Authorization"), ContentType: r.Header.Get("Content-Type"), Body: body}
		p.mu.Lock()
		p.reqs = append(p.reqs, rec)
		respond := p.respond
		p.mu.Unlock()
		status, text := respond(rec)
		w.WriteHeader(status)
		io.WriteString(w, text)
	}))
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	token := filepath.Join(dir, "run-token")
	writeFile(t, token, "run-token-value\n")
	t.Setenv(core.EnvProxyURL, srv.URL+"/")
	t.Setenv(core.EnvTokenFile, token)
	t.Setenv(core.EnvConnection, "github")
	// Tokens in the env must never be used.
	t.Setenv("JINGLES_RUN_TOKEN", "env-token")
	t.Setenv("GITHUB_TOKEN", "rw-token")
	return p
}

func (p *fakeProxy) sent() []recorded {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]recorded(nil), p.reqs...)
}

func refuse(status int, reason string) func(recorded) (int, string) {
	b, _ := json.Marshal(core.Refusal{Refused: reason, Action: "pr.approve"})
	return func(recorded) (int, string) { return status, string(b) }
}

func TestProxyClientNeedsTheTokenFile(t *testing.T) {
	p := newFakeProxy(t)
	setRunKind(t, ghcore.KindPR)
	for _, path := range []string{"", "/nonexistent/token", writeEmpty(t)} {
		t.Setenv(core.EnvTokenFile, path)
		if r := runMain(GhGetMain, "repos/"+testRepo+"/pulls/7"); r.code != podkit.ExitUsage || !strings.Contains(r.stderr, "run token") {
			t.Errorf("token file %q: %+v", path, r)
		}
		if r := runMain(ghMain, "api", "GET", "/repos/"+testRepo+"/pulls/7"); r.code != podkit.ExitUsage {
			t.Errorf("token file %q: %+v", path, r)
		}
	}
	if len(p.sent()) != 0 {
		t.Error("a helper fell back to a token from the environment")
	}
}

func writeEmpty(t *testing.T) string {
	path := filepath.Join(t.TempDir(), "empty")
	writeFile(t, path, "\n")
	return path
}

// ghMain adapts GhMain, which also reads stdin, to runMain.
func ghMain(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	return GhMain(ctx, args, strings.NewReader(`{"from":"stdin"}`), stdout, stderr)
}
