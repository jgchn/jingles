package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/core"
)

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

// setup writes a config.yaml on free ports and a fake GitHub that has nothing.
func setup(t *testing.T, health int) options {
	t.Helper()
	dir := t.TempDir()
	cfg := fmt.Sprintf(`
owner: jgchn
connections:
  github:
    adapter: github
    repos: [inference-sim/inference-sim]
llm: { base_url: "http://litellm" }
images: { agent: a, sandbox: s }
cluster: { data_dir: %q, health_port: %d, api_proxy_port: %d, sandbox_api_port: %d }
`, dir, health, freePort(t), freePort(t))
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
	}))
	t.Cleanup(gh.Close)
	return options{configPath: path, kube: fake.NewClientset(), githubURL: gh.URL,
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestServesHealthAndStopsOnCancel(t *testing.T) {
	health := freePort(t)
	o := setup(t, health)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, o) }()

	url := fmt.Sprintf("http://127.0.0.1:%d/healthz", health)
	var body string
	for range 200 {
		if resp, err := http.Get(url); err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			body = string(b)
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if body != "ok" {
		t.Fatalf("/healthz = %q", body)
	}
	cancel() // what SIGTERM does
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("graceful shutdown returned %v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("serve did not stop")
	}
}

func TestExitsWithAnErrorWhenAServerCannotRun(t *testing.T) {
	busy, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	o := setup(t, busy.Addr().(*net.TCPAddr).Port)
	err = serve(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Errorf("serve = %v", err)
	}
}

func TestIssueBranch(t *testing.T) {
	issue := &core.Run{Subject: ghclient.Key("github", core.KindIssue, "o/r", 12)}
	if re := issueBranch(issue); re == nil || !re.MatchString("jingles/issue-12") || re.MatchString("jingles/issue-123") {
		t.Errorf("issue pattern = %v", re)
	}
	if re := issueBranch(&core.Run{Subject: ghclient.Key("github", core.KindPR, "o/r", 12)}); re != nil {
		t.Errorf("a PR may create a branch: %v", re)
	}
}
