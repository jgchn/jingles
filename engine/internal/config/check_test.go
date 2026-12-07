package config

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/rpc"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
)

// checked is c checked by its adapters as the controller checks it, the
// test's adapters run through serve (loopback).
func checked(t *testing.T, c *Config) *Config {
	t.Helper()
	local := &loopback.Adapters{Infos: testAdapters}
	t.Cleanup(local.Close)
	conns := &engadapter.Connections{Registry: &engadapter.Registry{}, Client: local.Client, Adapters: c.Adapters}
	conns.Discover(context.Background())
	return c.Checked(context.Background(), conns)
}

// checkErr joins what Checked found wrong: each connection off, each agent
// dropped, and the alerts.
func (c *Config) checkErr() error {
	var errs []error
	for _, conn := range c.Origins() {
		if err := c.checks.off[conn]; err != nil {
			errs = append(errs, err)
		}
	}
	for _, agent := range sortedKeys(c.checks.dropped) {
		errs = append(errs, c.checks.dropped[agent])
	}
	return errors.Join(append(errs, c.AlertsErr())...)
}

// parseChecked is Parse, then Checked: its error is either's, so a test sees
// every problem config.yaml has, as the controller would report it.
func parseChecked(t *testing.T, b []byte) (*Config, error) {
	t.Helper()
	cfg, err := Parse(b)
	if err != nil {
		return nil, err
	}
	cfg = checked(t, cfg)
	return cfg, cfg.checkErr()
}

// stubChecker answers for connection fake with a fixed Info, and whatever
// check says to each check; every other connection is unavailable.
type stubChecker struct{ check func() error }

func (s *stubChecker) Reported(conn string) (rpc.Info, error) {
	if conn != "fake" {
		return rpc.Info{}, fmt.Errorf("connection %s: %w", conn, engadapter.ErrUnavailable)
	}
	return rpc.Info{Name: "fake", InterfaceVersion: rpc.InterfaceVersion, ChecksActions: true}, nil
}

func (s *stubChecker) Check(_ context.Context, _ string, req rpc.CheckRequest) (rpc.CheckResponse, error) {
	if err := s.check(); err != nil {
		return rpc.CheckResponse{}, err
	}
	voc := adapter.Vocabulary{Actions: map[string]adapter.ActionSpec{"pr.read": {Read: true}, "pr.comment": {}}, Scopes: map[string]adapter.ScopeSpec{"own": {}}}
	return rpc.CheckResponse{Vocabulary: &voc}, nil
}

func TestLiveKeepsAFailedConnectionOff(t *testing.T) {
	raw, err := Parse([]byte(minimal + "agents: { a: { fake: { read: [pr.read] } } }\n"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	var alerts []string
	checkErr := errors.New("actions.pr.comment: refused")
	ch := &stubChecker{check: func() error { return checkErr }}
	live := NewLive(ctx, raw, ch, func(_, text string) { alerts = append(alerts, text) })
	if err := live.Get().Off("fake"); err == nil || !engadapter.Unavailable(err) || !strings.Contains(err.Error(), "refused") {
		t.Errorf("off = %v", err)
	}
	if len(alerts) != 1 || !strings.Contains(alerts[0], "connection fake is off") {
		t.Errorf("alerts = %q", alerts)
	}
	live.Refresh(ctx)
	if len(alerts) != 1 {
		t.Errorf("a problem that holds is alerted again: %q", alerts)
	}
	// An adapter that went down is alerted where it is found, not here.
	checkErr = fmt.Errorf("connection fake: %w", engadapter.ErrUnavailable)
	live.Refresh(ctx)
	if err := live.Get().Off("fake"); err == nil || len(alerts) != 1 {
		t.Errorf("off while down = %v, alerts %q", err, alerts)
	}
	checkErr = nil
	live.Set(ctx, raw)
	if err := live.Get().Off("fake"); err != nil {
		t.Errorf("off once it passed: %v", err)
	}
	if _, ok := live.Get().Agents["a"]; !ok || len(alerts) != 1 {
		t.Errorf("agents = %v, alerts %q", live.Get().Agents, alerts)
	}
}

// A built-in adapter's connection is an ordinary one, named after its adapter;
// its vocabulary is its adapter's, and Builtin says an agent needs no grant
// entry on it.
func TestBuiltinConnection(t *testing.T) {
	const base = `
owner: jgchn
connections:
  fake: { adapter: fake }
  %s: { adapter: ledger }
llm: { base_url: "http://litellm" }
images: { agent: a, sandbox: s }
agents:
  reader:
    %s: { read: [ledger.read] }
`
	cfg, err := parseChecked(t, []byte(fmt.Sprintf(base, "ledger", "ledger")))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.Builtin("ledger") || cfg.Builtin("fake") {
		t.Errorf("Builtin(ledger) = %v, Builtin(fake) = %v", cfg.Builtin("ledger"), cfg.Builtin("fake"))
	}
	if _, ok := cfg.Actions("ledger")["ledger.read"]; !ok {
		t.Errorf("ledger's actions = %v", cfg.Actions("ledger"))
	}
	if _, err := parseChecked(t, []byte(fmt.Sprintf(base, "ledger-b", "ledger-b"))); err == nil || !strings.Contains(err.Error(), "a connection of built-in adapter ledger is named ledger") {
		t.Errorf("a built-in's connection under another name: err = %v", err)
	}
}
