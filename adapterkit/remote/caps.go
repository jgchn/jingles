package remote

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// Each capability's wrapper over a conn, all of which a handle embeds.
type (
	source       struct{ c *conn }
	viewer       struct{ c *conn }
	baseliner    struct{ c *conn }
	acknowledger struct{ c *conn }
	runVars      struct{ c *conn }
	endActor     struct{ c *conn }
	notifier     struct{ c *conn }
	api          struct{ c *conn }
	workspace    struct{ c *conn }
	upkeep       struct{ c *conn }
)

// handle is an open connection: it implements every capability interface and
// has those its adapter reported (an adapter.Capabler), so the core asks it
// with adapter.As.
type handle struct {
	source
	viewer
	baseliner
	acknowledger
	runVars
	endActor
	notifier
	api
	workspace
	upkeep
	caps []adapter.Capability
}

func (h *handle) Capabilities() []adapter.Capability { return h.caps }

// DecodeLegacy reads a snapshot the store kept before the wire form, of the
// adapter's own type, with the adapter's code.
func (h *handle) DecodeLegacy(ctx context.Context, stored string) (core.Snapshot, error) {
	w, err := h.source.c.cl.DecodeSnapshot(ctx, stored)
	if err != nil {
		return nil, err
	}
	return h.source.c.snapshot(w)
}

// syncTimeout bounds a call whose interface method takes no context (View,
// RunVars).
const syncTimeout = time.Minute

func (s source) Kinds() []adapter.KindSchema { return s.c.info.Kinds }

// Poll sends w as data. Its Unfinished becomes the subjects of Last and
// Refresh it reports true for, the only ones a source closes on its own; its
// Listed hears the scopes the adapter listed, in order, before Poll returns.
// Each change's Old is w.Last's snapshot of its key. With a deadline on ctx, the
// adapter gets four fifths of the time left as its budget, so what it found
// before its budget ran out comes back before ctx ends.
func (s source) Poll(ctx context.Context, w adapter.Watch) ([]adapter.Change, error) {
	req := rpc.Watch{
		Kind: w.Kind, ClosedWithin: w.ClosedWithin, Agents: w.Agents, Refresh: w.Refresh,
		Listed: w.Listed != nil, Options: w.Options, Now: w.Now,
	}
	if dl, ok := ctx.Deadline(); ok {
		req.Budget = max(time.Until(dl)*4/5, time.Millisecond)
	}
	keys := sortedKeys(w.Last)
	var err error
	if req.Last, err = encodeAll(w.Last); err != nil {
		return nil, err
	}
	if req.Closed, err = encodeAll(w.Closed); err != nil {
		return nil, err
	}
	if w.Unfinished != nil {
		for _, k := range append(keys, w.Refresh...) {
			if !slices.Contains(req.Unfinished, k) && w.Unfinished(k) {
				req.Unfinished = append(req.Unfinished, k)
			}
		}
	}
	var resp rpc.PollResponse
	if err := s.c.call(ctx, rpc.PathPoll, req, &resp); err != nil {
		return nil, err
	}
	if w.Listed != nil {
		for _, l := range resp.Listed {
			w.Listed(l.Scope, l.Agents)
		}
	}
	// The parts of a joined error stay one level deep, as the core alerts each.
	var errs []error
	if err := resp.Error.Err(); err != nil {
		errs = []error{err}
		if j, ok := err.(interface{ Unwrap() []error }); ok {
			errs = j.Unwrap()
		}
	}
	var out []adapter.Change
	for _, ch := range resp.Changes {
		snap, err := s.c.snapshot(ch.New)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		c := adapter.Change{Key: ch.Key, New: snap, Agents: ch.Agents}
		if old, ok := w.Last[ch.Key]; ok {
			c.Old = old
		}
		out = append(out, c)
	}
	if len(errs) == 1 {
		return out, errs[0]
	}
	return out, errors.Join(errs...)
}

// View is snap itself when the adapter cannot be asked (logged), as for an
// adapter that is not a Viewer.
func (v viewer) View(snap core.Snapshot, options map[string]any) core.Snapshot {
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	defer cancel()
	out, err := v.view(ctx, snap, options)
	if err != nil {
		v.c.log().Error("adapter: view", "connection", v.c.name, "subject", snap.Key(), "err", err)
		return snap
	}
	return out
}

func (v viewer) view(ctx context.Context, snap core.Snapshot, options map[string]any) (core.Snapshot, error) {
	wire, err := rpc.Encode(snap)
	if err != nil {
		return nil, err
	}
	var resp rpc.SnapshotResponse
	if err := v.c.call(ctx, rpc.PathView, rpc.ViewRequest{Snapshot: wire, Options: options}, &resp); err != nil {
		return nil, err
	}
	return v.c.snapshot(resp.Snapshot)
}

func (b baseliner) LastActed(ctx context.Context, agent string, key core.SubjectKey) (string, error) {
	var resp rpc.LastActedResponse
	err := b.c.call(ctx, rpc.PathLastActed, rpc.LastActedRequest{Agent: agent, Key: key}, &resp)
	return resp.Version, err
}

func (a acknowledger) Acknowledge(ctx context.Context, snap core.Snapshot, since time.Time, match *regexp.Regexp, reaction string) (time.Time, error) {
	wire, err := rpc.Encode(snap)
	if err != nil {
		return time.Time{}, err
	}
	var resp rpc.AcknowledgeResponse
	req := rpc.AcknowledgeRequest{Snapshot: wire, Since: since, Match: match.String(), Reaction: reaction}
	if err := a.c.call(ctx, rpc.PathAcknowledge, req, &resp); err != nil {
		return time.Time{}, err
	}
	return resp.Acked, resp.Error.Err()
}

// RunVars is nil when the adapter cannot be asked (logged).
func (r runVars) RunVars(snap core.Snapshot) map[string]string {
	ctx, cancel := context.WithTimeout(context.Background(), syncTimeout)
	defer cancel()
	wire, err := rpc.Encode(snap)
	var resp rpc.RunVarsResponse
	if err == nil {
		err = r.c.call(ctx, rpc.PathRunVars, rpc.RunVarsRequest{Snapshot: wire}, &resp)
	}
	if err != nil {
		r.c.log().Error("adapter: run vars", "connection", r.c.name, "subject", snap.Key(), "err", err)
	}
	return resp.Vars
}

func (e endActor) Do(ctx context.Context, action string, run adapter.Run, snap core.Snapshot) error {
	wire, err := rpc.Encode(snap)
	if err != nil {
		return err
	}
	return e.c.call(ctx, rpc.PathEndDo, rpc.DoRequest{Action: action, Run: run, Snapshot: wire}, nil)
}

func (n notifier) Notify(ctx context.Context, to, text string) error {
	return n.c.call(ctx, rpc.PathNotify, rpc.NotifyRequest{To: to, Text: text}, nil)
}

// Handle keeps call.Log in the Client's Calls while the adapter handles the
// call, and takes the entry back as the adapter left it, keeping the run,
// agent, subject, method, path, and Seq the core gave it.
func (a api) Handle(ctx context.Context, call adapter.Call, grant adapter.Grant) (adapter.Response, error) {
	id, done := a.c.cl.Calls.add(a.c.name, call.Log)
	defer done()
	entry := call.Log.Entry()
	req := rpc.HandleRequest{CallID: id, Grant: grant, Call: rpc.Call{
		Run: call.Run, Method: call.Method, Path: call.Path, RawPath: call.RawPath, RawQuery: call.RawQuery,
		Header: call.Header, Body: call.Body, Entry: *entry,
	}}
	var resp rpc.HandleResponse
	if err := a.c.call(ctx, rpc.PathHandle, req, &resp); err != nil {
		return adapter.Response{}, err
	}
	adoptEntry(entry, resp.Entry)
	return resp.Response, resp.Error.Err()
}

// adoptEntry copies the adapter's version of an entry into dst but for what
// says whose call it is (the run, agent, subject, method, and path, which names
// the connection), so an adapter cannot log a call as another run's or another
// connection's.
func adoptEntry(dst *core.AuditEntry, src core.AuditEntry) {
	src.RunID, src.Agent, src.Subject = dst.RunID, dst.Agent, dst.Subject
	src.Method, src.Path = dst.Method, dst.Path
	if dst.Seq != 0 {
		src.Seq = dst.Seq
	}
	*dst = src
}

// Settle sets each entry to what the adapter settled it as.
func (a api) Settle(ctx context.Context, unknown []*adapter.AuditEntry) error {
	req := rpc.SettleRequest{Entries: make([]core.AuditEntry, len(unknown))}
	for i, e := range unknown {
		req.Entries[i] = *e
	}
	var resp rpc.SettleResponse
	if err := a.c.call(ctx, rpc.PathSettle, req, &resp); err != nil {
		return err
	}
	if len(resp.Entries) != len(unknown) {
		return errors.New("the adapter settled a different number of entries")
	}
	for i, e := range unknown {
		adoptEntry(e, resp.Entries[i])
	}
	return resp.Error.Err()
}

func (w workspace) Prepare(ctx context.Context, run adapter.Run) (adapter.PodPatch, error) {
	var resp rpc.PrepareResponse
	err := w.c.call(ctx, rpc.PathPrepare, rpc.RunRequest{Run: run}, &resp)
	return resp.Patch, err
}

func (w workspace) Cleanup(ctx context.Context, run adapter.Run) error {
	return w.c.call(ctx, rpc.PathCleanup, rpc.RunRequest{Run: run}, nil)
}

func (u upkeep) Tick(ctx context.Context) error {
	return u.c.call(ctx, rpc.PathTick, rpc.Empty{}, nil)
}

func (u upkeep) Reconcile(ctx context.Context) error {
	return u.c.call(ctx, rpc.PathReconcile, rpc.Empty{}, nil)
}

func sortedKeys(m map[core.SubjectKey]core.Snapshot) []core.SubjectKey {
	return slices.SortedFunc(maps.Keys(m), func(a, b core.SubjectKey) int { return strings.Compare(a.String(), b.String()) })
}

// encodeAll is m's snapshots on the wire, sorted by key.
func encodeAll(m map[core.SubjectKey]core.Snapshot) ([]rpc.Wire, error) {
	var out []rpc.Wire
	for _, k := range sortedKeys(m) {
		wire, err := rpc.Encode(m[k])
		if err != nil {
			return nil, err
		}
		out = append(out, wire)
	}
	return out, nil
}
