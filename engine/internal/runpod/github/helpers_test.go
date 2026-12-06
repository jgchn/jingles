package github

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
	"github.com/jgchn/jingles/engine/internal/runner"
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

// worktree prepares PR 7's worktree from the mirror.
func (m testMirror) worktree(t *testing.T, identity bool) (string, string) {
	t.Helper()
	w := runner.Worktree{Mirror: m.mirror, Dir: filepath.Join(m.data, "worktrees", testRepo, "7"), Ref: "refs/pull/7/head"}
	name, email := "", ""
	if identity {
		name, email = "jgchn", "jgchn@users.noreply.github.com"
	}
	sha, err := w.Prepare(name, email)
	if err != nil {
		t.Fatal(err)
	}
	return w.Dir, sha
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
	setRunKind(t, core.KindPR)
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

func TestMain(m *testing.M) {
	// Helpers read config.yaml through $JINGLES_CONFIG; give every test one.
	dir, err := os.MkdirTemp("", "runner-config")
	if err != nil {
		panic(err)
	}
	cfg := filepath.Join(dir, "config.yaml")
	os.WriteFile(cfg, []byte("owner: jgchn\nconnections: { github: { adapter: github, repos: ["+testRepo+"] } }\nllm: { base_url: \"https://litellm.test\" }\n"+
		"images: { agent: img, sandbox: img }\n"), 0o644)
	os.Setenv("JINGLES_CONFIG", cfg)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
