package adapter

import (
	"context"
	"log/slog"
	"regexp"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// LegacyDecoder reads a snapshot the store kept before the wire form
// (core.EncodeSnapshot's), of its adapter's own type, with the adapter's code.
// Every handle Connections opens is one, as is a remote one.
type LegacyDecoder interface {
	DecodeLegacy(ctx context.Context, stored string) (core.Snapshot, error)
}

// local is a handle opened in the controller's process. The store gives back
// snapshots in their wire form (*rpc.Snapshot); local hands the adapter each
// as its own type (rpc.Local), as serve does for an adapter in its own pod, so
// its code is the same either way. It has what its handle has.
type local struct{ h any }

var _ LegacyDecoder = local{}

func (l local) Capabilities() []adapter.Capability { return adapter.CapabilitiesOf(l.h) }

// own is snap as its adapter's own type; a snapshot not from the store is one.
func own(snap core.Snapshot) (core.Snapshot, error) {
	w, ok := snap.(*rpc.Snapshot)
	if !ok {
		return snap, nil
	}
	return rpc.Local(w.Wire())
}

// ownOr is own(snap), or snap itself, logged, when it cannot be read, for a
// method that has no error to return.
func ownOr(snap core.Snapshot) core.Snapshot {
	o, err := own(snap)
	if err != nil {
		slog.Error("adapter: reading a stored snapshot", "subject", snap.Key(), "err", err)
		return snap
	}
	return o
}

func (l local) DecodeLegacy(ctx context.Context, stored string) (core.Snapshot, error) {
	if d, ok := l.h.(LegacyDecoder); ok {
		return d.DecodeLegacy(ctx, stored)
	}
	return core.DecodeSnapshot(stored)
}

func (l local) Kinds() []adapter.KindSchema { return l.h.(adapter.Source).Kinds() }

func (l local) Poll(ctx context.Context, w adapter.Watch) ([]adapter.Change, error) {
	last := w.Last
	w.Last = make(map[core.SubjectKey]core.Snapshot, len(last))
	for k, snap := range last {
		o, err := own(snap)
		if err != nil {
			return nil, err
		}
		w.Last[k] = o
	}
	changes, err := l.h.(adapter.Source).Poll(ctx, w)
	// Each change's Old is the core's, as it gave it.
	for i := range changes {
		if old, ok := last[changes[i].Key]; ok {
			changes[i].Old = old
		}
	}
	return changes, err
}

func (l local) View(snap core.Snapshot, options map[string]any) core.Snapshot {
	return l.h.(adapter.Viewer).View(ownOr(snap), options)
}

func (l local) LastActed(ctx context.Context, agent string, key core.SubjectKey) (string, error) {
	return l.h.(adapter.Baseliner).LastActed(ctx, agent, key)
}

func (l local) Acknowledge(ctx context.Context, snap core.Snapshot, since time.Time, match *regexp.Regexp, reaction string) (time.Time, error) {
	o, err := own(snap)
	if err != nil {
		return time.Time{}, err
	}
	return l.h.(adapter.Acknowledger).Acknowledge(ctx, o, since, match, reaction)
}

func (l local) RunVars(snap core.Snapshot) map[string]string {
	return l.h.(adapter.RunVars).RunVars(ownOr(snap))
}

func (l local) Do(ctx context.Context, action string, run adapter.Run, snap core.Snapshot) error {
	o, err := own(snap)
	if err != nil {
		return err
	}
	return l.h.(adapter.EndActor).Do(ctx, action, run, o)
}

func (l local) Notify(ctx context.Context, to, text string) error {
	return l.h.(adapter.Notifier).Notify(ctx, to, text)
}

func (l local) Handle(ctx context.Context, call adapter.Call, grant adapter.Grant) (adapter.Response, error) {
	return l.h.(adapter.API).Handle(ctx, call, grant)
}

func (l local) Settle(ctx context.Context, unknown []*adapter.AuditEntry) error {
	return l.h.(adapter.API).Settle(ctx, unknown)
}

func (l local) Prepare(ctx context.Context, run adapter.Run) (adapter.PodPatch, error) {
	return l.h.(adapter.Workspace).Prepare(ctx, run)
}

func (l local) Cleanup(ctx context.Context, run adapter.Run) error {
	return l.h.(adapter.Workspace).Cleanup(ctx, run)
}

func (l local) Tick(ctx context.Context) error { return l.h.(adapter.Upkeep).Tick(ctx) }

func (l local) Reconcile(ctx context.Context) error { return l.h.(adapter.Upkeep).Reconcile(ctx) }

// localHost is the Host of an adapter in the controller's process: its stored
// subjects come back as its own type, as serve's Host client gives them.
type localHost struct{ adapter.Host }

func (h localHost) GetSubject(ctx context.Context, key core.SubjectKey) (core.Snapshot, error) {
	snap, err := h.Host.GetSubject(ctx, key)
	if err != nil {
		return nil, err
	}
	return own(snap)
}
