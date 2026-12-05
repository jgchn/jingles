package main

import (
	"context"
	"errors"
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

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/rpc"
	adapterserve "github.com/jgchn/jingles/adapterkit/serve"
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

// setup writes a config.yaml on free ports and a fake GitHub that has nothing,
// for a controller that runs its compiled-in adapters.
func setup(t *testing.T, health, hostAPI int) options {
	t.Helper()
	return setupWith(t, health, hostAPI, "github: { adapter: github, repos: [inference-sim/inference-sim] }", "http://unused/{connection}")
}

// setupWith is setup with config.yaml's connections and cluster.adapter_url.
func setupWith(t *testing.T, health, hostAPI int, connections, adapterURL string) options {
	t.Helper()
	dir := t.TempDir()
	cfg := fmt.Sprintf(`
owner: jgchn
connections:
  %s
llm: { base_url: "http://litellm" }
images: { agent: a, sandbox: s }
cluster: { data_dir: %q, health_port: %d, api_proxy_port: %d, sandbox_api_port: %d, host_api_port: %d, adapter_url: %q }
`, connections, dir, health, freePort(t), freePort(t), hostAPI, adapterURL)
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte("[]"))
	}))
	t.Cleanup(gh.Close)
	return options{configPath: path, kube: fake.NewClientset(), tokensDir: filepath.Join(dir, "tokens"),
		connection: func(c *adapter.Connection) { c.Settings["api_url"] = gh.URL }, local: true,
		log: slog.New(slog.NewTextHandler(io.Discard, nil))}
}

func TestServesHealthAndStopsOnCancel(t *testing.T) {
	health := freePort(t)
	o := setup(t, health, freePort(t))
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
	o := setup(t, busy.Addr().(*net.TCPAddr).Port, freePort(t))
	err = serve(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Errorf("serve = %v", err)
	}
}

// The host API answers a connection's adapter by its token, read from the
// mounted token when the call comes, and refuses any other token.
func TestServesTheHostAPIByToken(t *testing.T) {
	health, hostAPI := freePort(t), freePort(t)
	o := setup(t, health, hostAPI)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, o) }()
	defer func() { cancel(); <-done }()

	// The token is mounted after the controller started.
	dir := filepath.Join(o.tokensDir, "github")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("gh-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d", hostAPI)
	gh := adapterserve.NewHost(url, "gh-token", nil)
	var err error
	for range 200 {
		if _, err = gh.ListRecords(ctx, "drafts"); err == nil || !errors.Is(err, rpc.ErrDown) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("the github connection's call: %v", err)
	}
	r, err := gh.PutRecord(ctx, adapter.Record{Collection: "drafts", ID: "1", Value: []byte(`{"n":1}`)})
	if err != nil || r.Revision != 1 {
		t.Fatalf("PutRecord = %+v, %v", r, err)
	}
	if got, err := gh.GetRecord(ctx, "drafts", "1"); err != nil || string(got.Value) != `{"n":1}` {
		t.Errorf("GetRecord = %+v, %v", got, err)
	}
	for _, tok := range []string{"wrong", ""} {
		if _, err := adapterserve.NewHost(url, tok, nil).ListRecords(ctx, "drafts"); !errors.Is(err, rpc.ErrUnauthorized) {
			t.Errorf("token %q: %v", tok, err)
		}
	}
}

// With remote adapters, the controller reaches each connection's adapter at
// cluster.adapter_url with the token mounted for it, checks the connection, and
// connects it: its Upkeep reconciles before any run on it.
func TestReachesRemoteAdapters(t *testing.T) {
	things := adaptertest.NewThings()
	srv := httptest.NewServer(http.StripPrefix("/full", adapterserve.Handler(adapterserve.Config{
		Info: adaptertest.FullInfo(things), Token: "full-token", Connection: adaptertest.FullName,
	})))
	defer srv.Close()
	o := setupWith(t, freePort(t), freePort(t), "full: { adapter: full }", srv.URL+"/{connection}")
	o.local = false
	dir := filepath.Join(o.tokensDir, adaptertest.FullName)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "token"), []byte("full-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, o) }()
	defer func() { cancel(); <-done }()
	for range 500 {
		if _, reconciled := things.Upkeep(); reconciled > 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the remote adapter's connection was never connected")
}
