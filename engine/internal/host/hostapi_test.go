package host

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapterkit/serve"
)

func init() {
	// The store reads the full fake's snapshots with its kind's schema.
	adapter.Register(adaptertest.FullInfo(nil))
}

// hostAPI serves e's Hosts as the controller does, the token of each
// connection in conns mounted under a temp dir, and returns its URL.
func (e *env) hostAPI(t *testing.T, conns ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, c := range conns {
		if err := os.MkdirAll(filepath.Join(dir, c), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, c, TokenFile), []byte("token-"+c+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tokens := Tokens{Dir: dir, Connections: func() []string { return []string{"fake", adaptertest.FullName, "gone"} }}
	srv := httptest.NewServer(remote.HostHandler(tokens.Lookup, func(conn string) adapter.Host { return e.hosts.For(conn) }))
	t.Cleanup(srv.Close)
	return srv.URL
}

// An adapter in its own pod calls the controller's Host with its connection's
// token, and is answered as that connection; another token is refused.
func TestHostAPIByToken(t *testing.T) {
	e := newEnv(t)
	url := e.hostAPI(t, "fake", adaptertest.FullName)
	th := &adaptertest.Thing{Origin: adaptertest.FullName, ID: "a", Rev: 2, At: t0, TTL: time.Hour}
	if err := e.st.PutSubject(ctx, th, t0); err != nil {
		t.Fatal(err)
	}

	full := serve.NewHost(url, "token-"+adaptertest.FullName, nil)
	// Its own subject comes back as the adapter's own type.
	snap, err := full.GetSubject(ctx, th.Key())
	if got, ok := snap.(*adaptertest.Thing); err != nil || !ok || got.TTL != time.Hour || !got.At.Equal(t0) {
		t.Errorf("GetSubject = %#v, %v", snap, err)
	}
	if _, err := full.PutRecord(ctx, adapter.Record{Collection: "c", ID: "1", Value: []byte(`{}`)}); err != nil {
		t.Fatal(err)
	}
	// The fake connection's token is the fake connection: it sees neither.
	fake := serve.NewHost(url, "token-fake", nil)
	if _, err := fake.GetSubject(ctx, th.Key()); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("another connection's subject: %v", err)
	}
	if rs, err := fake.ListRecords(ctx, "c"); err != nil || len(rs) != 0 {
		t.Errorf("another connection's records: %v, %v", rs, err)
	}
	// A wrong token, none, and one of a connection without a mounted token.
	for _, tok := range []string{"wrong", "", "token-gone"} {
		if _, err := serve.NewHost(url, tok, nil).ListRecords(ctx, "c"); !errors.Is(err, rpc.ErrUnauthorized) {
			t.Errorf("token %q: %v", tok, err)
		}
	}
}

// While the controller's remote handle runs an API call, the adapter reaches
// that call's Ledger through the host API by its call id.
func TestHostAPILedgerDuringHandle(t *testing.T) {
	e := newEnv(t)
	url := e.hostAPI(t, adaptertest.FullName)
	things := adaptertest.NewThings(&adaptertest.Thing{ID: "a", Rev: 1, At: t0})
	token := "token-" + adaptertest.FullName
	adp := httptest.NewServer(serve.Handler(serve.Config{
		Info: adaptertest.FullInfo(things), Host: serve.NewHost(url, token, nil), Token: token,
		Connection: adaptertest.FullName, Log: slog.New(slog.DiscardHandler),
	}))
	t.Cleanup(adp.Close)
	client := &remote.Client{URL: adp.URL, Token: token, Calls: e.calls}
	h, err := client.Open(ctx, adapter.Connection{Name: adaptertest.FullName})
	if err != nil {
		t.Fatal(err)
	}
	api, ok := adapter.As[adapter.API](h)
	if !ok {
		t.Fatal("the full fake's connection is not an API")
	}

	run := e.run(t, "bot", core.SubjectKey{Origin: adaptertest.FullName, Kind: adaptertest.KindThing, ID: "a"})
	log := &adaptertest.Ledger{Host: e.hosts.For(adaptertest.FullName), E: core.AuditEntry{
		RunID: run.ID, Agent: run.Agent, Subject: run.Subject, Method: http.MethodPost, Path: "/" + adaptertest.FullName + "/things/a",
	}}
	call := adapter.Call{Run: run, Method: http.MethodPost, Path: "/things/a", Body: []byte("tag"), Log: log}
	resp, err := api.Handle(ctx, call, adapter.Grant{Agent: "bot", Act: []adapter.Act{{Action: adaptertest.ActionWrite}}})
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("Handle = %+v, %v", resp, err)
	}
	if got := log.Calls(); !slices.Equal(got, []string{"count", "pending", "update"}) {
		t.Errorf("the adapter called the Ledger's %v", got)
	}
	es, err := e.st.RunAudit(ctx, run.ID)
	if err != nil || len(es) != 1 || es[0].Marker != fmt.Sprintf("run=%d call=1", run.ID) || es[0].Action != adaptertest.ActionWrite {
		t.Errorf("audit = %+v, %v", es, err)
	}
}
