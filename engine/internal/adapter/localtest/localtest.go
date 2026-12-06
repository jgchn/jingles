// Package localtest runs a test's config.yaml connections on adapters in the
// test's process (loopback): each connection's through serve, reached over
// the RPC, so a test's engine, proxy, and agent files see adapters only as
// the controller does.
package localtest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/remote"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/adapter/loopback"
	"github.com/jgchn/jingles/engine/internal/config"
)

// Adapters are a test's connections, config.yaml's and the built-ins, on
// loopback adapters.
type Adapters struct {
	Local    *loopback.Adapters
	Conns    *engadapter.Connections
	Registry *engadapter.Registry
	raw      func() *config.Config

	mu   sync.Mutex
	down map[string]bool
}

// New runs cfg's connections on local's adapters, each opened with what cfg
// says of it, changed by connection when set (a test's Hosts, say). Their
// adapters have reported once it returns; a built-in that local does not run
// stays unavailable.
func New(t testing.TB, cfg func() *config.Config, local *loopback.Adapters, connection func(adapter.Connection) adapter.Connection) *Adapters {
	t.Helper()
	t.Cleanup(local.Close)
	a := &Adapters{Local: local, Registry: &engadapter.Registry{}, raw: cfg, down: map[string]bool{}}
	a.Conns = &engadapter.Connections{
		Registry: a.Registry, Client: a.client,
		Adapters: func() map[string]string { return cfg().Adapters() },
		Connection: func(name string) (adapter.Connection, error) {
			c := a.Config()
			if err := c.Off(name); err != nil {
				return adapter.Connection{}, err
			}
			conn := adapter.Connection{Name: name}
			if !engadapter.Builtin(name) {
				var ok bool
				if _, conn, ok = c.AdapterConnection(name); !ok {
					return conn, fmt.Errorf("no connection %s", name)
				}
			}
			if connection != nil {
				conn = connection(conn)
			}
			return conn, nil
		},
	}
	for _, ev := range a.Conns.Discover(context.Background()) {
		if ev.Err != nil {
			t.Logf("connection %s: %v", ev.Conn, ev.Err)
		}
	}
	return a
}

// client is local's client of connection name, through a transport that
// fails while the test has the connection down.
func (a *Adapters) client(name, adp string) (*remote.Client, error) {
	c, err := a.Local.Client(name, adp)
	if err != nil {
		return nil, err
	}
	cp := *c
	cp.HTTP = &http.Client{Transport: downable{a, name}}
	return &cp, nil
}

// SetDown takes connection conn's adapter down, or brings it back: while it
// is down, every call to it fails as one to a pod that is gone.
func (a *Adapters) SetDown(conn string, down bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.down[conn] = down
}

type downable struct {
	a    *Adapters
	conn string
}

func (d downable) RoundTrip(r *http.Request) (*http.Response, error) {
	d.a.mu.Lock()
	down := d.a.down[d.conn]
	d.a.mu.Unlock()
	if down {
		return nil, errors.New("connection refused")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// Config is the test's config, as its adapters checked it now: a test may
// change its config at any time.
func (a *Adapters) Config() *config.Config { return a.raw().Checked(context.Background(), a.Conns) }

// Parse is config.Parse, then Checked by infos as the controller checks it.
// Its error is either's: every connection that is off and every agent left
// out, but a built-in not among infos.
func Parse(t testing.TB, b []byte, infos ...adapter.Info) (*config.Config, error) {
	t.Helper()
	raw, err := config.Parse(b)
	if err != nil {
		return nil, err
	}
	a := New(t, func() *config.Config { return raw }, &loopback.Adapters{Infos: infos}, nil)
	cfg := a.Config()
	var errs []error
	for _, conn := range cfg.Origins() {
		linked := slices.ContainsFunc(infos, func(i adapter.Info) bool { return i.Name == cfg.Adapters()[conn] })
		if linked || !engadapter.Builtin(conn) {
			errs = append(errs, cfg.Off(conn))
		}
	}
	for _, agent := range slices.Sorted(maps.Keys(raw.Agents)) {
		errs = append(errs, cfg.Dropped(agent))
	}
	return cfg, errors.Join(append(errs, cfg.AlertsErr())...)
}
