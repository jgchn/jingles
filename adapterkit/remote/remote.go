// Package remote is the controller's side of package rpc: Client opens a
// connection on an adapter's process and gives back a handle that has the
// capabilities the adapter reports (asked with adapter.As), so the core uses it
// as it uses one compiled in; HostHandler serves the adapter's calls back to
// the controller.
package remote

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// ErrDown is wrapped by every error of a call that did not reach the adapter,
// or that it did not answer as an adapter does: the adapter is down.
var ErrDown = rpc.ErrDown

// Client calls one connection's adapter.
type Client struct {
	URL   string // such as http://jingles-adapter-github:8090
	Token string // the connection's bearer token
	HTTP  *http.Client
	// Calls is where Handle keeps each call's Ledger while the adapter may
	// reach it through the host API; nil leaves the adapter no Ledger.
	Calls *Calls
	Log   *slog.Logger // nil means slog.Default()
}

func (c *Client) caller() rpc.Caller { return rpc.Caller{URL: c.URL, Token: c.Token, HTTP: c.HTTP} }

// Info is what the adapter reports of itself, checked: an adapter of another
// interface version, or with a malformed schema, is an error.
func (c *Client) Info(ctx context.Context) (rpc.Info, error) {
	var info rpc.Info
	if err := c.caller().Call(ctx, rpc.PathInfo, nil, nil, &info); err != nil {
		return rpc.Info{}, err
	}
	return info, info.Validate()
}

// Check runs the adapter's Info.Settings and Info.Actions on a connection's
// settings and definitions (rpc.CheckRequestOf).
func (c *Client) Check(ctx context.Context, req rpc.CheckRequest) (rpc.CheckResponse, error) {
	var resp rpc.CheckResponse
	err := c.caller().Call(ctx, rpc.PathCheck, nil, req, &resp)
	return resp, err
}

// Options runs the adapter's Info.Options on an agent file's source options.
func (c *Client) Options(ctx context.Context, req rpc.OptionsRequest) (map[string]any, error) {
	var resp rpc.OptionsResponse
	err := c.caller().Call(ctx, rpc.PathOptions, nil, req, &resp)
	return resp.Options, err
}

// DecodeSnapshot asks the adapter to read a snapshot the store kept before the
// wire form (core.EncodeSnapshot), and returns it as the wire form.
func (c *Client) DecodeSnapshot(ctx context.Context, stored string) (rpc.Wire, error) {
	var resp rpc.SnapshotResponse
	err := c.caller().Call(ctx, rpc.PathDecode, nil, rpc.DecodeRequest{Stored: stored}, &resp)
	return resp.Snapshot, err
}

// Open opens connection cn on the adapter (which adds its own secrets) and
// returns its handle: an adapter.Capabler with the capabilities the adapter
// reported for it (rpc.HandleCapabilities). A call on it that finds the
// connection no longer open (the adapter restarted) opens it again and is
// retried once.
func (c *Client) Open(ctx context.Context, cn adapter.Connection) (any, error) {
	info, err := c.Info(ctx)
	if err != nil {
		return nil, err
	}
	body, err := rpc.EncodeConnection(cn)
	if err != nil {
		return nil, err
	}
	cc := &conn{cl: c, info: info, name: cn.Name, body: body}
	caps, err := cc.open(ctx)
	if err != nil {
		return nil, err
	}
	for _, cp := range caps {
		if !slices.Contains(adapter.Capabilities, cp) {
			return nil, fmt.Errorf("connection %s: unknown capability %q", cn.Name, cp)
		}
		if slices.Contains(sourceOnly, cp) && !slices.Contains(caps, adapter.CapSource) {
			return nil, fmt.Errorf("connection %s: capabilities %v extend a source it does not have", cn.Name, caps)
		}
	}
	return &handle{
		source: source{cc}, viewer: viewer{cc}, baseliner: baseliner{cc}, acknowledger: acknowledger{cc},
		runVars: runVars{cc}, endActor: endActor{cc}, notifier: notifier{cc}, api: api{cc},
		workspace: workspace{cc}, upkeep: upkeep{cc}, caps: caps,
	}, nil
}

// sourceOnly are the capabilities that extend a Source and mean nothing without it.
var sourceOnly = []adapter.Capability{adapter.CapViewer, adapter.CapBaseliner, adapter.CapAcknowledger, adapter.CapRunVars, adapter.CapEndActor}

// conn is one open connection on the adapter, which every capability wrapper
// of its handle calls through.
type conn struct {
	cl   *Client
	info rpc.Info
	name string
	body []byte // the Connection's JSON, to open it again

	mu   sync.Mutex
	hash string
}

func (c *conn) open(ctx context.Context) ([]adapter.Capability, error) {
	var resp rpc.OpenResponse
	if err := c.cl.caller().Call(ctx, rpc.PathOpen, nil, json.RawMessage(c.body), &resp); err != nil {
		return nil, fmt.Errorf("opening connection %s: %w", c.name, err)
	}
	c.mu.Lock()
	c.hash = resp.Hash
	c.mu.Unlock()
	return resp.Capabilities, nil
}

// call calls path on the open connection, opening it again once if the adapter
// no longer has it open.
func (c *conn) call(ctx context.Context, path string, in, out any) error {
	for try := 0; ; try++ {
		c.mu.Lock()
		header := http.Header{rpc.HeaderOpen: {c.hash}}
		c.mu.Unlock()
		err := c.cl.caller().Call(ctx, path, header, in, out)
		if try > 0 || !errors.Is(err, rpc.ErrNotOpen) {
			return err
		}
		if _, err := c.open(ctx); err != nil {
			return err
		}
	}
}

// snapshot reads a snapshot the adapter sent with its kind's schema.
func (c *conn) snapshot(w rpc.Wire) (*rpc.Snapshot, error) {
	schema, ok := c.info.Kind(w.Key.Kind)
	if !ok {
		return nil, fmt.Errorf("connection %s sent a snapshot of kind %q, which it does not publish", c.name, w.Key.Kind)
	}
	return rpc.DecodeSnapshot(w, schema)
}

func (c *conn) log() *slog.Logger {
	if c.cl.Log != nil {
		return c.cl.Log
	}
	return slog.Default()
}

// Calls holds the Ledger of each API call in flight on a remote adapter, by
// connection and call id, for the host API to reach. It is safe for
// concurrent use; the zero value is ready.
type Calls struct {
	mu    sync.Mutex
	calls map[callKey]adapter.Ledger
}

type callKey struct{ conn, id string }

// add keeps l as conn's call id until done is called.
func (cs *Calls) add(conn string, l adapter.Ledger) (id string, done func()) {
	id = rand.Text()
	if cs == nil {
		return id, func() {}
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	if cs.calls == nil {
		cs.calls = map[callKey]adapter.Ledger{}
	}
	k := callKey{conn, id}
	cs.calls[k] = l
	return id, func() {
		cs.mu.Lock()
		delete(cs.calls, k)
		cs.mu.Unlock()
	}
}

// Ledger is the Ledger of connection conn's call id, while Handle runs: a
// controller's Host.Ledger answers with it.
func (cs *Calls) Ledger(conn, id string) (adapter.Ledger, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	l, ok := cs.calls[callKey{conn, id}]
	if !ok {
		return nil, fmt.Errorf("call %s: %w", id, adapter.ErrNotFound)
	}
	return l, nil
}
