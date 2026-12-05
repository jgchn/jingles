package conformance

import (
	"context"
	"log/slog"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/adapterkit/serve"
)

// Remote is an adapter served over the real RPC on httptest: serve in front of
// the adapter, remote's client and host API in front of the controller's Host.
type Remote struct {
	Client *remote.Client
	// Handle is the open connection, over the RPC.
	Handle any
	// Calls are the in-flight API calls the host API reaches.
	Calls *remote.Calls
	// AdapterURL and HostURL are the two servers; Token is what both take.
	AdapterURL, HostURL, Token string
}

// Start serves info over the RPC, with c's Secrets mounted as files the
// adapter reads, and host as the controller's services (nil means an empty
// adaptertest.Host), and opens c. The servers stop when t ends.
func Start(t testing.TB, info adapter.Info, c adapter.Connection, host adapter.Host) *Remote {
	t.Helper()
	if host == nil {
		host = adaptertest.NewHost()
	}
	r := &Remote{Calls: &remote.Calls{}, Token: "token-" + c.Name}
	hostSrv := httptest.NewServer(remote.HostHandler(
		func(tok string) (string, bool) { return c.Name, tok == r.Token },
		func(string) adapter.Host { return callsHost{Host: host, calls: r.Calls, conn: c.Name} },
	))
	t.Cleanup(hostSrv.Close)
	dir := t.TempDir()
	for role, v := range c.Secrets {
		d := filepath.Join(dir, c.Name, role)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "value"), v, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	adpSrv := httptest.NewServer(serve.Handler(serve.Config{
		Info: info, Host: serve.NewHost(hostSrv.URL, r.Token, nil), Token: r.Token, Connection: c.Name,
		Secrets: func(conn string) (map[string][]byte, error) { return serve.ReadSecrets(dir, conn) },
		Log:     slog.New(slog.DiscardHandler),
	}))
	t.Cleanup(adpSrv.Close)
	r.AdapterURL, r.HostURL = adpSrv.URL, hostSrv.URL
	r.Client = &remote.Client{URL: adpSrv.URL, Token: r.Token, Calls: r.Calls}
	h, err := r.Client.Open(context.Background(), c)
	if err != nil {
		t.Fatalf("opening %s over the RPC: %v", c.Name, err)
	}
	r.Handle = h
	return r
}

// callsHost is a controller's Host whose Ledger is the in-flight call's.
type callsHost struct {
	adapter.Host
	calls *remote.Calls
	conn  string
}

func (h callsHost) Ledger(id string) (adapter.Ledger, error) { return h.calls.Ledger(h.conn, id) }
