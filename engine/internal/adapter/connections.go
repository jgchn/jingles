// Package adapter is the controller's side of the adapter boundary, which
// adapterkit/adapter defines: the adapters it reaches over RPC (package
// remote), what they reported of themselves (Registry), and the connections it
// opens on them (Connections).
package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// ErrUnavailable is a connection that may not be used now: its adapter is
// down, was refused, or has not reported, or the connection has not passed its
// check. What needs it waits until it is back.
var ErrUnavailable = errors.New("unavailable")

// Unavailable reports whether err says a connection's adapter cannot be used
// now (ErrUnavailable, or a call that did not reach it), rather than that the
// adapter answered with a failure.
func Unavailable(err error) bool {
	return errors.Is(err, ErrUnavailable) || errors.Is(err, remote.ErrDown)
}

// Timeouts of the calls Connections makes itself.
const (
	infoTimeout  = 5 * time.Second
	checkTimeout = 30 * time.Second
)

// Connections reaches each connection's adapter, keeps what it reports
// (Discover), and opens each connection on it once, so every capability of a
// connection shares one handle. A connection is opened again when what it is
// opened with changes, such as config.yaml reloading with other repos. It is
// safe for concurrent use.
type Connections struct {
	Registry *Registry
	// Adapters are the connections to reach and the adapter each must be:
	// config.yaml's connections and the built-ins.
	Adapters func() map[string]string
	// Connection is what connection name is opened with. An error wrapping
	// ErrUnavailable means it may not be opened now (it failed its check).
	Connection func(name string) (adapter.Connection, error)
	// Client reaches connection name's adapter, of adapter adp.
	Client func(name, adp string) (*remote.Client, error)

	mu    sync.Mutex
	conns map[string]*connState
}

type connState struct {
	adapter string
	client  *remote.Client
	// info is what the adapter last reported; zero until it reports, and after
	// it was refused.
	info rpc.Info
	err  error // why it is unavailable; nil while it answers
	// checks are /v1/check's answers by request, which hold while info does.
	checks map[string]checkAnswer
	open   *opened
	// opening is held while the connection opens, so it opens once.
	opening sync.Mutex
}

type checkAnswer struct {
	resp rpc.CheckResponse
	err  error
}

type opened struct {
	body   []byte // the Connection as sent, rpc.EncodeConnection's
	handle any
}

// Event is what Discover found new about one connection's adapter.
type Event struct {
	Conn string
	// Err is nil when the adapter answered for the first time, the first time
	// since it was unavailable, or with a changed Info. Otherwise it is why the
	// adapter became unavailable (down: remote.ErrDown; or refused, such as for
	// another interface version), reported once until that changes.
	Err error
}

// errNoReport is a connection's state before its adapter first answers.
var errNoReport = fmt.Errorf("its adapter %w", ErrNotReported)

// Discover asks every connection's adapter what it is (/v1/info) and reports
// what changed, in connection order. The registry takes each adapter's Info
// from its first connection (by name) that answers.
func (cs *Connections) Discover(ctx context.Context) []Event {
	want := cs.Adapters()
	names := slices.Sorted(maps.Keys(want))
	cs.mu.Lock()
	if cs.conns == nil {
		cs.conns = map[string]*connState{}
	}
	for name := range cs.conns {
		if _, ok := want[name]; !ok {
			delete(cs.conns, name)
		}
	}
	for _, name := range names {
		if st := cs.conns[name]; st == nil || st.adapter != want[name] {
			cs.conns[name] = &connState{adapter: want[name], err: errNoReport}
		}
	}
	cs.mu.Unlock()

	type answer struct {
		client *remote.Client
		info   rpc.Info
		err    error
	}
	answers := make([]answer, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Go(func() {
			a := &answers[i]
			if a.client, a.err = cs.client(name, want[name]); a.err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(ctx, infoTimeout)
			defer cancel()
			a.info, a.err = a.client.Info(ctx)
			if a.err == nil && a.info.Name != want[name] {
				a.err = fmt.Errorf("its adapter reports itself as %s, not %s", a.info.Name, want[name])
			}
		})
	}
	wg.Wait()

	var events []Event
	cs.mu.Lock()
	for i, name := range names {
		st, a := cs.conns[name], answers[i]
		switch {
		case a.err == nil:
			if st.err != nil || !reflect.DeepEqual(st.info, a.info) {
				events = append(events, Event{Conn: name})
				// What it answered before may not be what its code answers now.
				st.checks = nil
				if !reflect.DeepEqual(st.info, a.info) {
					st.open = nil
				}
			}
			st.info, st.err = a.info, nil
		default:
			if !errors.Is(a.err, remote.ErrDown) {
				st.info, st.checks, st.open = rpc.Info{}, nil, nil // refused: nothing it said holds
			}
			if st.err == nil || st.err.Error() != a.err.Error() {
				events = append(events, Event{Conn: name, Err: a.err})
			}
			st.err = a.err
		}
	}
	first := map[string]*connState{}
	for _, name := range names {
		if st := cs.conns[name]; st.err == nil && first[st.adapter] == nil {
			first[st.adapter] = st
		}
	}
	cs.mu.Unlock()
	for _, st := range first {
		cs.Registry.set(st.info, st.client)
	}
	return events
}

// client is connection name's client, made once per adapter.
func (cs *Connections) client(name, adp string) (*remote.Client, error) {
	cs.mu.Lock()
	st := cs.conns[name]
	c := st.client
	cs.mu.Unlock()
	if c != nil {
		return c, nil
	}
	c, err := cs.Client(name, adp)
	if err != nil {
		return nil, err
	}
	cs.mu.Lock()
	st.client = c
	cs.mu.Unlock()
	return c, nil
}

// state is connection name's state, or nil when Discover has not seen it.
func (cs *Connections) state(name string) *connState {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	return cs.conns[name]
}

// Available is nil while connection name's adapter answers, else why not
// (wrapping ErrUnavailable).
func (cs *Connections) Available(name string) error {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.conns[name]
	switch {
	case st == nil:
		return fmt.Errorf("connection %s: %w: %w", name, ErrUnavailable, errNoReport)
	case st.err != nil:
		return fmt.Errorf("connection %s: %w: %w", name, ErrUnavailable, st.err)
	}
	return nil
}

// Reported is what connection name's adapter last reported, kept while it is
// down; an error (wrapping ErrUnavailable) before it reported or once it was
// refused.
func (cs *Connections) Reported(name string) (rpc.Info, error) {
	cs.mu.Lock()
	defer cs.mu.Unlock()
	st := cs.conns[name]
	if st == nil || st.info.Name == "" {
		err := errNoReport
		if st != nil {
			err = st.err
		}
		return rpc.Info{}, fmt.Errorf("connection %s: %w: %w", name, ErrUnavailable, err)
	}
	return st.info, nil
}

// Check runs /v1/check on connection name's adapter. Its answers are kept
// while the adapter's Info holds, so a check is asked again only when what is
// checked or the adapter changes, and a down adapter's connection keeps what
// it last answered.
func (cs *Connections) Check(ctx context.Context, name string, req rpc.CheckRequest) (rpc.CheckResponse, error) {
	key, err := json.Marshal(req)
	if err != nil {
		return rpc.CheckResponse{}, err
	}
	cs.mu.Lock()
	st := cs.conns[name]
	var ans checkAnswer
	ok := st != nil
	if ok {
		ans, ok = st.checks[string(key)]
	}
	cs.mu.Unlock()
	if ok {
		return ans.resp, ans.err
	}
	if err := cs.Available(name); err != nil {
		return rpc.CheckResponse{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	resp, err := st.client.Check(ctx, req)
	if Unavailable(err) || ctx.Err() != nil {
		return resp, fmt.Errorf("connection %s: %w: %w", name, ErrUnavailable, err)
	}
	cs.mu.Lock()
	if st.checks == nil {
		st.checks = map[string]checkAnswer{}
	}
	st.checks[string(key)] = checkAnswer{resp, err}
	cs.mu.Unlock()
	return resp, err
}

// Handle is the open handle of connection name.
func (cs *Connections) Handle(ctx context.Context, name string) (any, error) {
	if err := cs.Available(name); err != nil {
		return nil, err
	}
	c, err := cs.Connection(name)
	if err != nil {
		return nil, err
	}
	body, err := rpc.EncodeConnection(c)
	if err != nil {
		return nil, err
	}
	st := cs.state(name)
	st.opening.Lock()
	defer st.opening.Unlock()
	cs.mu.Lock()
	o := st.open
	cs.mu.Unlock()
	if o != nil && bytes.Equal(o.body, body) {
		return o.handle, nil
	}
	h, err := st.client.Open(ctx, c)
	if err != nil {
		return nil, err
	}
	cs.mu.Lock()
	st.open = &opened{body: body, handle: h}
	cs.mu.Unlock()
	return h, nil
}

// Source is connection name's Source.
func (cs *Connections) Source(ctx context.Context, name string) (adapter.Source, error) {
	h, err := cs.Handle(ctx, name)
	if err != nil {
		return nil, err
	}
	src, ok := adapter.As[adapter.Source](h)
	if !ok {
		return nil, fmt.Errorf("connection %s is not a source", name)
	}
	return src, nil
}

// Notifier is connection name's Notifier.
func (cs *Connections) Notifier(ctx context.Context, name string) (adapter.Notifier, error) {
	h, err := cs.Handle(ctx, name)
	if err != nil {
		return nil, err
	}
	n, ok := adapter.As[adapter.Notifier](h)
	if !ok {
		return nil, fmt.Errorf("connection %s cannot take alerts", name)
	}
	return n, nil
}

// LegacyDecoder reads a snapshot the store kept before the wire form
// (core.EncodeSnapshot's), of its adapter's own type, with the adapter's code.
// A remote handle is one.
type LegacyDecoder interface {
	DecodeLegacy(ctx context.Context, stored string) (core.Snapshot, error)
}
