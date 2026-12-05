package adapter_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapterkit/serve"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/agentfile"
)

// pod is the full fake adapter's pod, served as its own image serves it, which
// a test can take down or have report another Info.
type pod struct {
	srv *httptest.Server

	mu     sync.Mutex
	down   bool
	report func(*rpc.Info) // changes what /v1/info answers; nil leaves it
}

func newPod(t *testing.T) *pod {
	p := &pod{}
	h := serve.Handler(serve.Config{Info: adaptertest.FullInfo(adaptertest.NewThings()), Token: "tok", Connection: adaptertest.FullName})
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		down, report := p.down, p.report
		p.mu.Unlock()
		switch {
		case down:
			// As a pod that is gone: the connection drops without an answer.
			conn, _, _ := w.(http.Hijacker).Hijack()
			conn.Close()
		case report != nil && r.URL.Path == rpc.PathInfo:
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			var info rpc.Info
			if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil {
				t.Error(err)
			}
			report(&info)
			json.NewEncoder(w).Encode(info)
		default:
			h.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func (p *pod) set(down bool, report func(*rpc.Info)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.down, p.report = down, report
}

// connections reaches the pod as connection full.
func (p *pod) connections() *engadapter.Connections {
	return &engadapter.Connections{
		Registry: &engadapter.Registry{},
		Adapters: func() map[string]string { return map[string]string{adaptertest.FullName: adaptertest.FullName} },
		Connection: func(name string) (adapter.Connection, error) {
			return adapter.Connection{Name: name}, nil
		},
		Client: func(string, string) (*remote.Client, error) {
			return &remote.Client{URL: p.srv.URL, Token: "tok"}, nil
		},
	}
}

// discover is what Discover found, as "conn" or "conn: error".
func discover(cs *engadapter.Connections) []string {
	var out []string
	for _, ev := range cs.Discover(context.Background()) {
		s := ev.Conn
		if ev.Err != nil {
			s += ": " + ev.Err.Error()
		}
		out = append(out, s)
	}
	return out
}

func TestDiscoverFirstReport(t *testing.T) {
	p := newPod(t)
	cs := p.connections()
	if err := cs.Available("full"); !engadapter.Unavailable(err) {
		t.Fatalf("available before it reported: %v", err)
	}
	if got := discover(cs); len(got) != 1 || got[0] != "full" {
		t.Fatalf("first report = %q", got)
	}
	if got := discover(cs); got != nil {
		t.Errorf("an unchanged report is news: %q", got)
	}
	if info, ok := cs.Registry.Info("full"); !ok || len(info.Kinds) != 1 || !info.ChecksSettings {
		t.Errorf("registry = %+v, %v", info, ok)
	}
	if _, err := cs.Registry.Schema(core.SubjectKey{Origin: "full", Kind: adaptertest.KindThing, ID: "1"}); err != nil {
		t.Error(err)
	}
	h, err := cs.Handle(context.Background(), "full")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := adapter.As[adapter.Upkeep](h); !ok {
		t.Error("the handle has no Upkeep")
	}
}

func TestDiscoverRefusesAnotherVersion(t *testing.T) {
	p := newPod(t)
	p.set(false, func(i *rpc.Info) { i.InterfaceVersion++ })
	cs := p.connections()
	got := discover(cs)
	if len(got) != 1 || !strings.Contains(got[0], "interface version") {
		t.Fatalf("events = %q", got)
	}
	if _, ok := cs.Registry.Info("full"); ok {
		t.Error("a refused adapter is in the registry")
	}
	if _, err := cs.Handle(context.Background(), "full"); !engadapter.Unavailable(err) {
		t.Errorf("handle of a refused adapter: %v", err)
	}
	if got := discover(cs); got != nil {
		t.Errorf("a refusal is reported again: %q", got)
	}
	p.set(false, nil)
	if got := discover(cs); len(got) != 1 || got[0] != "full" {
		t.Errorf("after an upgrade = %q", got)
	}
}

func TestDiscoverDownThenUp(t *testing.T) {
	p := newPod(t)
	cs := p.connections()
	discover(cs)
	if _, err := cs.Handle(context.Background(), "full"); err != nil {
		t.Fatal(err)
	}
	p.set(true, nil)
	got := discover(cs)
	if len(got) != 1 || !strings.HasPrefix(got[0], "full: ") {
		t.Fatalf("down = %q", got)
	}
	if got := discover(cs); got != nil {
		t.Errorf("an outage is reported again: %q", got)
	}
	if err := cs.Available("full"); !engadapter.Unavailable(err) || !errors.Is(err, remote.ErrDown) {
		t.Errorf("available while down: %v", err)
	}
	if _, err := cs.Source(context.Background(), "full"); !engadapter.Unavailable(err) {
		t.Errorf("source while down: %v", err)
	}
	// What it reported holds while it is down, so its agents stay checked.
	if _, err := cs.Reported("full"); err != nil {
		t.Errorf("reported while down: %v", err)
	}
	p.set(false, nil)
	if got := discover(cs); len(got) != 1 || got[0] != "full" {
		t.Fatalf("up = %q", got)
	}
	if _, err := cs.Source(context.Background(), "full"); err != nil {
		t.Error(err)
	}
}

// thingWatcher is an agent file whose trigger reads the full fake's rev.
const thingWatcher = `---
kind: agent
name: thing-watcher
description: "Watches things."
runtime: claude
tools: Read
source: { connection: full, kind: thing, every: 1m }
triggers:
  changed: old.rev != new.rev
result_line: STATUS
ends:
  DONE: {}
---
Look at the thing.
`

func TestSchemaChangeRechecksAgents(t *testing.T) {
	p := newPod(t)
	cs := p.connections()
	discover(cs)
	load := func() error { _, err := agentfile.Parse("thing-watcher.md", thingWatcher, cs.Registry); return err }
	if err := load(); err != nil {
		t.Fatal(err)
	}
	gen := cs.Registry.Generation()
	p.set(false, func(i *rpc.Info) { delete(i.Kinds[0].Fields, "rev") })
	if got := discover(cs); len(got) != 1 {
		t.Fatalf("schema change = %q", got)
	}
	if cs.Registry.Generation() == gen {
		t.Error("a schema change left the generation")
	}
	if err := load(); err == nil || !strings.Contains(err.Error(), "rev") {
		t.Errorf("agent on a field that is gone: %v", err)
	}
	p.set(false, nil)
	discover(cs)
	if err := load(); err != nil {
		t.Errorf("agent once the field is back: %v", err)
	}
}

func TestCheckWaitsForTheAdapter(t *testing.T) {
	p := newPod(t)
	cs := p.connections()
	ctx := context.Background()
	if _, err := cs.Check(ctx, "full", rpc.CheckRequest{}); !engadapter.Unavailable(err) {
		t.Errorf("check before it reported: %v", err)
	}
	discover(cs)
	bad := rpc.CheckRequest{Settings: map[string]any{"color": 7}}
	if _, err := cs.Check(ctx, "full", bad); err == nil || engadapter.Unavailable(err) {
		t.Errorf("bad settings: %v", err)
	}
	resp, err := cs.Check(ctx, "full", rpc.CheckRequest{Settings: map[string]any{}})
	if err != nil || resp.Settings["color"] != "blue" {
		t.Errorf("check = %+v, %v", resp, err)
	}
	// A kept answer holds while the adapter is down.
	p.set(true, nil)
	discover(cs)
	if _, err := cs.Check(ctx, "full", bad); err == nil || engadapter.Unavailable(err) {
		t.Errorf("bad settings while down: %v", err)
	}
	if _, err := cs.Check(ctx, "full", rpc.CheckRequest{Settings: map[string]any{"color": "red"}}); !engadapter.Unavailable(err) {
		t.Errorf("a new check while down: %v", err)
	}
}
