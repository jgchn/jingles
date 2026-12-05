// Package adapter is the controller's side of the adapter boundary, which
// adapterkit/adapter defines: the connections it opens and holds.
package adapter

import (
	"context"
	"fmt"
	"reflect"
	"sync"

	"github.com/jgchn/jingles/adapterkit/adapter"
)

// Connections opens each connection once and holds its handle, so every
// capability of a connection shares one handle (for GitHub, one client and its
// listing state). A connection is opened again when what it is opened with
// changes, such as config.yaml reloading with other repos. It is safe for
// concurrent use.
type Connections struct {
	// Connection is what the connection named name is opened with, and the name
	// of its adapter.
	Connection func(name string) (adapter string, c adapter.Connection, err error)
	// Open opens a connection; nil means the registered adapter's Info.Open.
	// Tests replace it to open adapters over fakes.
	Open func(ctx context.Context, adapter string, c adapter.Connection) (any, error)
	// Host is the Host connection name is opened with, when Connection gave it
	// none; nil leaves it none. A built-in is opened with only its name and
	// this Host, as in its own pod.
	Host func(name string) adapter.Host

	mu   sync.Mutex
	open map[string]*opened
}

type opened struct {
	adapter string
	conn    adapter.Connection
	handle  any
}

// Handle is the open handle of connection name.
func (cs *Connections) Handle(ctx context.Context, name string) (any, error) {
	adp, c, err := name, adapter.Connection{Name: name}, error(nil)
	if !adapter.Builtin(name) {
		if adp, c, err = cs.Connection(name); err != nil {
			return nil, err
		}
	}
	cs.mu.Lock()
	defer cs.mu.Unlock()
	// What a connection is opened with is compared without its Host, the
	// controller's own, which need not compare equal to itself.
	host := c.Host
	c.Host = nil
	if o := cs.open[name]; o != nil && o.adapter == adp && reflect.DeepEqual(o.conn, c) {
		return o.handle, nil
	}
	if host == nil && cs.Host != nil {
		host = cs.Host(name)
	}
	withHost := c
	withHost.Host = host
	h, err := cs.openOne(ctx, adp, withHost)
	if err != nil {
		return nil, fmt.Errorf("opening connection %s: %w", name, err)
	}
	if cs.open == nil {
		cs.open = map[string]*opened{}
	}
	cs.open[name] = &opened{adapter: adp, conn: c, handle: h}
	return h, nil
}

// openOne opens c in the controller's process, its handle and Host local to
// the adapter's code.
func (cs *Connections) openOne(ctx context.Context, adp string, c adapter.Connection) (any, error) {
	if c.Host != nil {
		c.Host = localHost{c.Host}
	}
	open := Open
	// A built-in has no outside system for a test to fake.
	if cs.Open != nil && !adapter.Builtin(adp) {
		open = cs.Open
	}
	h, err := open(ctx, adp, c)
	if err != nil {
		return nil, err
	}
	return local{h}, nil
}

// Open opens c with the registered adapter adp's Info.Open.
func Open(ctx context.Context, adp string, c adapter.Connection) (any, error) {
	info, ok := adapter.Lookup(adp)
	if !ok {
		return nil, fmt.Errorf("unknown adapter %q", adp)
	}
	if info.Open == nil {
		return nil, fmt.Errorf("adapter %s cannot be opened", adp)
	}
	return info.Open(ctx, c)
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
