package serve_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapterkit/serve"
)

func write(t *testing.T, path, v string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(v), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestReadSecrets(t *testing.T) {
	dir := t.TempDir()
	write(t, filepath.Join(dir, "github", "write", "token"), "w-token\n")
	write(t, filepath.Join(dir, "github", "read", "..data", "token"), "ignored")
	write(t, filepath.Join(dir, "github", "read", "token"), "r-token")
	write(t, filepath.Join(dir, "other", "write", "token"), "not mine")
	got, err := serve.ReadSecrets(dir, "github")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || !bytes.Equal(got["write"], []byte("w-token")) || !bytes.Equal(got["read"], []byte("r-token")) {
		t.Errorf("secrets %q", got)
	}
	if got, err := serve.ReadSecrets(dir, "slack"); err != nil || len(got) != 0 {
		t.Errorf("no mounts: %q, %v", got, err)
	}
	write(t, filepath.Join(dir, "github", "write", "second"), "x")
	if _, err := serve.ReadSecrets(dir, "github"); err == nil || !strings.Contains(err.Error(), "want one key") {
		t.Errorf("two keys: %v", err)
	}
}

func open(t *testing.T, c serve.Config, conn adapter.Connection) error {
	t.Helper()
	c.Token = "tok"
	srv := httptest.NewServer(serve.Handler(c))
	defer srv.Close()
	_, err := (&remote.Client{URL: srv.URL, Token: "tok"}).Open(context.Background(), conn)
	return err
}

func TestOpenRefuses(t *testing.T) {
	info := adaptertest.FullInfo(adaptertest.NewThings())
	if err := open(t, serve.Config{Info: info, Connection: "full-a"}, adapter.Connection{Name: "full-b"}); !errors.Is(err, rpc.ErrBadRequest) {
		t.Errorf("another connection: %v", err)
	}
	// A source whose Kinds are not Info.Kinds would emit what agent files were
	// not checked against.
	info.Kinds = []adapter.KindSchema{{Kind: adaptertest.KindThing, Fields: map[string]adapter.Type{"id": adapter.String}}}
	if err := open(t, serve.Config{Info: info}, adapter.Connection{Name: "full"}); err == nil || !strings.Contains(err.Error(), "Info.Kinds") {
		t.Errorf("kinds that differ: %v", err)
	}
	failing := adapter.Info{Name: "broken", Capabilities: []adapter.Capability{adapter.CapAPI},
		Open: func(context.Context, adapter.Connection) (any, error) { return nil, errors.New("no such org") }}
	if err := open(t, serve.Config{Info: failing}, adapter.Connection{Name: "broken"}); err == nil || !strings.Contains(err.Error(), "no such org") {
		t.Errorf("a failing open: %v", err)
	}
}

// A call names its connection by hash: a stale one is not open, and a
// capability the handle lacks is not implemented.
func TestCallRouting(t *testing.T) {
	notifyOnly := adapter.Info{Name: "pager", Open: func(context.Context, adapter.Connection) (any, error) { return pager{}, nil }}
	srv := httptest.NewServer(serve.Handler(serve.Config{Info: notifyOnly, Token: "tok"}))
	defer srv.Close()
	c := rpc.Caller{URL: srv.URL, Token: "tok"}
	ctx := context.Background()
	var resp rpc.OpenResponse
	if err := c.Call(ctx, rpc.PathOpen, nil, adapter.Connection{Name: "pager"}, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Capabilities) != 1 || resp.Capabilities[0] != rpc.CapNotifier {
		t.Errorf("capabilities %v", resp.Capabilities)
	}
	if err := c.Call(ctx, rpc.PathNotify, http.Header{rpc.HeaderOpen: {"stale"}}, rpc.NotifyRequest{To: "x"}, nil); !errors.Is(err, rpc.ErrNotOpen) {
		t.Errorf("a stale hash: %v", err)
	}
	open := http.Header{rpc.HeaderOpen: {resp.Hash}}
	if err := c.Call(ctx, rpc.PathNotify, open, rpc.NotifyRequest{To: "x"}, nil); err != nil {
		t.Errorf("notify: %v", err)
	}
	if err := c.Call(ctx, rpc.PathPoll, open, rpc.Watch{}, nil); !errors.Is(err, rpc.ErrNotImplemented) {
		t.Errorf("poll on a notifier: %v", err)
	}
}

type pager struct{}

func (pager) Notify(context.Context, string, string) error { return nil }
