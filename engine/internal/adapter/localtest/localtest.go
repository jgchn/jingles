// Package localtest runs compiled-in adapters for tests as the controller
// runs them (adapter.Local): each connection's through serve, reached over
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
	"github.com/jgchn/jingles/engine/internal/config"
)

// Registry is a registry of the compiled-in adapters named, each reported as
// the controller hears it, from a connection named after it. close stops them.
func Registry(names ...string) (reg *engadapter.Registry, close func()) {
	local := &engadapter.Local{}
	reg = &engadapter.Registry{}
	want := map[string]string{}
	for _, n := range names {
		want[n] = n
	}
	conns := &engadapter.Connections{Registry: reg, Client: local.Client, Adapters: func() map[string]string { return want }}
	for _, ev := range conns.Discover(context.Background()) {
		if ev.Err != nil {
			panic(fmt.Sprintf("localtest: %v", ev.Err))
		}
	}
	return reg, local.Close
}

// Adapters are a test's connections, config.yaml's and the built-ins, on
// compiled-in adapters.
type Adapters struct {
	Local    *engadapter.Local
	Conns    *engadapter.Connections
	Registry *engadapter.Registry
	raw      func() *config.Config

	mu   sync.Mutex
	down map[string]bool
}

// New runs cfg's connections on local's adapters, each opened with what cfg
// says of it, changed by connection when set (a test's Hosts, say). Their
// adapters have reported once it returns; a built-in that is not compiled into
// the test stays unavailable.
func New(t testing.TB, cfg func() *config.Config, local *engadapter.Local, connection func(adapter.Connection) adapter.Connection) *Adapters {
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

// Parse is config.Parse, then Checked by the compiled-in adapters as the
// controller checks it. Its error is either's: every connection that is off and
// every agent left out, but a built-in not compiled into the test.
func Parse(t testing.TB, b []byte) (*config.Config, error) {
	t.Helper()
	raw, err := config.Parse(b)
	if err != nil {
		return nil, err
	}
	a := New(t, func() *config.Config { return raw }, &engadapter.Local{}, nil)
	cfg := a.Config()
	var errs []error
	for _, conn := range cfg.Origins() {
		if _, compiled := adapter.Lookup(cfg.Adapters()[conn]); compiled || !engadapter.Builtin(conn) {
			errs = append(errs, cfg.Off(conn))
		}
	}
	for _, agent := range slices.Sorted(maps.Keys(raw.Agents)) {
		errs = append(errs, cfg.Dropped(agent))
	}
	return cfg, errors.Join(errs...)
}
