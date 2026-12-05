// Package loopback runs adapters in this process as the controller reaches
// them: each connection's adapter on its own loopback listener through serve,
// reached over the RPC with a remote.Client. Tests run adapters over fakes
// with it, and configure checks config.yaml with the adapters it links. The
// controller never uses it: it reaches only adapter pods.
package loopback

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sync"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapterkit/serve"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
)

// Adapters runs the adapters it is given, each connection's as its own pod
// runs it, so a client (Client, engadapter.Connections' Client) reaches them
// only as the controller reaches an adapter pod. It is safe for concurrent
// use.
type Adapters struct {
	// Infos are the adapters it runs, by Info.Name.
	Infos []adapter.Info
	// Open opens connection c of adapter adp; nil means the adapter's
	// Info.Open. Tests open adapters over fakes with it; a built-in always
	// opens with its own.
	Open func(ctx context.Context, adp string, c adapter.Connection) (any, error)
	// Host is connection conn's Host; nil leaves the adapter none.
	Host func(conn string) adapter.Host
	// Secrets reads connection conn's secrets each time it opens; nil opens
	// it with none.
	Secrets func(conn string) (map[string][]byte, error)
	// Calls is the clients' Calls, through which an adapter's Host reaches
	// the Ledger of a call it handles; nil gives Adapters its own.
	Calls *remote.Calls

	mu      sync.Mutex
	own     remote.Calls
	servers map[string]*localServer
	closed  bool
}

type localServer struct {
	adapter string
	client  *remote.Client
	srv     *http.Server
}

// Client is the client of connection conn's adapter adp, started on first
// use.
func (l *Adapters) Client(conn, adp string) (*remote.Client, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, errors.New("loopback adapters are closed")
	}
	if s := l.servers[conn]; s != nil && s.adapter == adp {
		return s.client, nil
	} else if s != nil {
		s.srv.Close()
	}
	i := slices.IndexFunc(l.Infos, func(info adapter.Info) bool { return info.Name == adp })
	if i < 0 {
		return nil, fmt.Errorf("adapter %s is not linked in", adp)
	}
	info := l.Infos[i]
	if l.Open != nil && !engadapter.Builtin(adp) {
		info.Open = func(ctx context.Context, c adapter.Connection) (any, error) { return l.Open(ctx, adp, c) }
	}
	calls := l.Calls
	if calls == nil {
		calls = &l.own
	}
	var host adapter.Host
	if l.Host != nil {
		if h := l.Host(conn); h != nil {
			host = localHost{Host: h, conn: conn, calls: calls}
		}
	}
	token := rand.Text()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: serve.Handler(serve.Config{Info: info, Host: host, Token: token, Connection: conn, Secrets: l.Secrets})}
	go srv.Serve(ln)
	if l.servers == nil {
		l.servers = map[string]*localServer{}
	}
	c := &remote.Client{URL: "http://" + ln.Addr().String(), Token: token, Calls: calls}
	l.servers[conn] = &localServer{adapter: adp, client: c, srv: srv}
	return c, nil
}

// Close stops every adapter.
func (l *Adapters) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	for _, s := range l.servers {
		s.srv.Close()
	}
}

// localHost is the Host of an adapter in this process: its stored subjects
// come back as its own type, as serve's Host client gives them, and a call's
// Ledger is the one its client keeps, as the host API answers.
type localHost struct {
	adapter.Host
	conn  string
	calls *remote.Calls
}

func (h localHost) GetSubject(ctx context.Context, key core.SubjectKey) (core.Snapshot, error) {
	snap, err := h.Host.GetSubject(ctx, key)
	if err != nil {
		return nil, err
	}
	if w, ok := snap.(*rpc.Snapshot); ok {
		return rpc.Local(w.Wire())
	}
	return snap, nil
}

func (h localHost) Ledger(callID string) (adapter.Ledger, error) {
	return h.calls.Ledger(h.conn, callID)
}

// Registry is a registry of infos, each reported as the controller hears it,
// from a connection named after its adapter. close stops them.
func Registry(infos ...adapter.Info) (reg *engadapter.Registry, close func()) {
	l := &Adapters{Infos: infos}
	reg = &engadapter.Registry{}
	want := map[string]string{}
	for _, info := range infos {
		want[info.Name] = info.Name
	}
	conns := &engadapter.Connections{Registry: reg, Client: l.Client, Adapters: func() map[string]string { return want }}
	for _, ev := range conns.Discover(context.Background()) {
		if ev.Err != nil {
			panic(fmt.Sprintf("loopback: %v", ev.Err))
		}
	}
	return reg, l.Close
}
