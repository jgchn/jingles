package adapter

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapterkit/serve"
)

// Local runs the adapters compiled into this binary, each connection's on its
// own loopback listener through serve, as its own pod runs it, so the
// controller reaches them only as it reaches a remote adapter (Client). It is
// how the controller runs them until they leave its binary, and how tests run
// adapters over fakes. It is safe for concurrent use.
type Local struct {
	// Open opens connection c of adapter adp; nil means the registered
	// adapter's Info.Open. Tests open adapters over fakes with it; a built-in
	// always opens with its own.
	Open func(ctx context.Context, adp string, c adapter.Connection) (any, error)
	// Host is connection conn's Host; nil leaves the adapter none.
	Host func(conn string) adapter.Host
	// Secrets reads connection conn's secrets each time it opens; nil opens
	// it with none.
	Secrets func(conn string) (map[string][]byte, error)
	// Calls is the clients' Calls, through which an adapter's Host reaches
	// the Ledger of a call it handles; nil gives Local its own.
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
func (l *Local) Client(conn, adp string) (*remote.Client, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, errors.New("local adapters are closed")
	}
	if s := l.servers[conn]; s != nil && s.adapter == adp {
		return s.client, nil
	} else if s != nil {
		s.srv.Close()
	}
	reg, ok := adapter.Lookup(adp)
	if !ok {
		return nil, fmt.Errorf("adapter %s is not compiled in", adp)
	}
	info := *reg
	if l.Open != nil && !Builtin(adp) {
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
func (l *Local) Close() {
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
