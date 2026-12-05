package runner

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/jgchn/jingles/engine/internal/core"
)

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

func TestProxyResponseRefusal(t *testing.T) {
	for _, tc := range []struct {
		status  int
		body    string
		refused bool
	}{
		{403, `{"refused":"pr.approve needs green CI"}`, true},
		{409, `{"refused":"the head moved","action":"pr.push"}`, true},
		{403, `{"message":"API rate limit exceeded"}`, false}, // GitHub's own 403
		{404, `{"refused":"x"}`, false},
		{403, `not json`, false},
		{403, `{"refused":""}`, false},
	} {
		r := &ProxyResponse{Status: tc.status, Body: []byte(tc.body)}
		if got := r.Refusal() != nil; got != tc.refused {
			t.Errorf("%d %s: refusal %v", tc.status, tc.body, got)
		}
	}
}

func TestProxyClientNeedsTheTokenFile(t *testing.T) {
	p := newFakeProxy(t)
	setRunKind(t, core.KindPR)
	for _, path := range []string{"", "/nonexistent/token", writeEmpty(t)} {
		t.Setenv(core.EnvTokenFile, path)
		if r := runMain(GhGetMain, "repos/"+testRepo+"/pulls/7"); r.code != ExitUsage || !strings.Contains(r.stderr, "run token") {
			t.Errorf("token file %q: %+v", path, r)
		}
		if r := runMain(ghMain, "api", "GET", "/repos/"+testRepo+"/pulls/7"); r.code != ExitUsage {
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
