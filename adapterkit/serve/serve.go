// Package serve runs an adapter as its own process: it serves the adapter's
// Info and the capabilities of its open connections over package rpc's /v1/
// endpoints, and gives each connection a Host that calls the controller's host
// API. An adapter's main is one line, serve.Main(info).
package serve

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"sync"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// Config is what Handler serves.
type Config struct {
	Info adapter.Info
	// Host is every opened connection's Connection.Host; nil leaves it nil.
	Host adapter.Host
	// Token is the bearer token every call must carry.
	Token string
	// Connection, when set, is the one connection this process serves (its pod
	// mounts only that connection's Secrets); opening any other is refused.
	Connection string
	// Secrets reads a connection's secrets, by role, each time it is opened;
	// nil opens it with none.
	Secrets func(conn string) (map[string][]byte, error)
	Log     *slog.Logger // nil means slog.Default()
}

// keepOpen is how many connections a server keeps open: a config reload opens
// a new one while calls on the old one finish.
const keepOpen = 4

type server struct {
	c Config

	mu    sync.Mutex
	open  map[string]any // handles by the hash of what they were opened with
	order []string       // hashes, oldest first
}

// Handler serves c.Info and its connections over /v1/.
func Handler(c Config) http.Handler {
	if c.Log == nil {
		c.Log = slog.Default()
	}
	s := &server{c: c, open: map[string]any{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+rpc.PathInfo, rpc.Handler(func(*http.Request, *rpc.Empty) (rpc.Info, error) {
		return rpc.InfoOf(c.Info), nil
	}))
	mux.HandleFunc("POST "+rpc.PathCheck, rpc.Handler(s.check))
	mux.HandleFunc("POST "+rpc.PathOptions, rpc.Handler(s.options))
	mux.HandleFunc("POST "+rpc.PathOpen, s.openConn)
	mux.HandleFunc("POST "+rpc.PathDecode, rpc.Handler(func(_ *http.Request, req *rpc.DecodeRequest) (rpc.SnapshotResponse, error) {
		snap, err := core.DecodeSnapshot(req.Stored)
		if err != nil || snap == nil {
			return rpc.SnapshotResponse{}, fmt.Errorf("%w: decoding a stored snapshot: %v", rpc.ErrBadRequest, err)
		}
		w, err := rpc.Encode(snap)
		return rpc.SnapshotResponse{Snapshot: w}, err
	}))
	s.routes(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !rpc.Authorized(r, c.Token) {
			rpc.WriteError(w, rpc.ErrUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func (s *server) check(_ *http.Request, req *rpc.CheckRequest) (rpc.CheckResponse, error) {
	out := rpc.CheckResponse{Settings: req.Settings}
	var errs []error
	if f := s.c.Info.Settings; f != nil {
		set, err := f(req.Settings, req.Scope)
		errs = append(errs, parts(err)...)
		out.Settings = set
	} else if len(req.Scope) > 0 {
		errs = append(errs, fmt.Errorf("scope: a %s connection takes none", s.c.Info.Name))
	}
	if f := s.c.Info.Actions; f != nil {
		v, err := f(req.Definitions())
		errs = append(errs, parts(err)...)
		out.Vocabulary = &v
	}
	if req.AlertTo != "" {
		errs = append(errs, s.c.Info.CheckAlertTo(req.AlertTo, req.Definitions()))
	}
	return out, errors.Join(errs...)
}

func (s *server) options(_ *http.Request, req *rpc.OptionsRequest) (rpc.OptionsResponse, error) {
	f := s.c.Info.Options
	if f == nil {
		return rpc.OptionsResponse{}, fmt.Errorf("%w: adapter %s takes no source options", rpc.ErrNotImplemented, s.c.Info.Name)
	}
	opts, err := f(req.Kind, req.Every, req.Options)
	return rpc.OptionsResponse{Options: opts}, errors.Join(parts(err)...)
}

// parts are err's problems: a joined error's parts, else err itself.
func parts(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	if err != nil {
		return []error{err}
	}
	return nil
}

// openConn opens the connection the body describes, unless one opened with the
// same bytes is open already, and names it by their hash.
func (s *server) openConn(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	var c adapter.Connection
	if err == nil {
		c, err = rpc.DecodeConnection(body)
	}
	if err != nil {
		rpc.WriteError(w, fmt.Errorf("%w: %v", rpc.ErrBadRequest, err))
		return
	}
	sum := sha256.Sum256(body)
	hash := hex.EncodeToString(sum[:])
	h, err := s.openHandle(context.WithoutCancel(r.Context()), hash, c)
	if err != nil {
		rpc.WriteError(w, err)
		return
	}
	rpc.WriteJSON(w, http.StatusOK, rpc.OpenResponse{Hash: hash, Capabilities: rpc.HandleCapabilities(s.c.Info, h)})
}

func (s *server) openHandle(ctx context.Context, hash string, c adapter.Connection) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if h, ok := s.open[hash]; ok {
		return h, nil
	}
	if s.c.Connection != "" && c.Name != s.c.Connection {
		return nil, fmt.Errorf("%w: this adapter serves connection %s, not %s", rpc.ErrBadRequest, s.c.Connection, c.Name)
	}
	if s.c.Info.Open == nil {
		return nil, fmt.Errorf("%w: adapter %s cannot be opened", rpc.ErrNotImplemented, s.c.Info.Name)
	}
	if s.c.Secrets != nil {
		var err error
		if c.Secrets, err = s.c.Secrets(c.Name); err != nil {
			return nil, err
		}
	}
	c.Host = s.c.Host
	h, err := s.c.Info.Open(ctx, c)
	if err != nil {
		return nil, fmt.Errorf("opening connection %s: %w", c.Name, err)
	}
	// Agent files are checked against Info.Kinds, so a source must emit those.
	if src, ok := adapter.As[adapter.Source](h); ok && !reflect.DeepEqual(src.Kinds(), s.c.Info.Kinds) {
		return nil, fmt.Errorf("connection %s: its source's kinds are not the adapter's Info.Kinds", c.Name)
	}
	s.open[hash] = h
	s.order = append(s.order, hash)
	if len(s.order) > keepOpen {
		delete(s.open, s.order[0])
		s.order = slices.Delete(s.order, 0, 1)
	}
	s.c.Log.Info("adapter: opened connection", "connection", c.Name, "hash", hash[:12])
	return h, nil
}

// handle is the open connection r names, as capability T.
func handle[T any](s *server, r *http.Request, name string) (T, error) {
	var zero T
	s.mu.Lock()
	h, ok := s.open[r.Header.Get(rpc.HeaderOpen)]
	s.mu.Unlock()
	if !ok {
		return zero, rpc.ErrNotOpen
	}
	t, ok := adapter.As[T](h)
	if !ok {
		return zero, fmt.Errorf("%w: the connection is not %s", rpc.ErrNotImplemented, name)
	}
	return t, nil
}

// route serves one capability's endpoint over the open connection as T.
func route[T, Req, Resp any](mux *http.ServeMux, s *server, path, name string, f func(t T, r *http.Request, req *Req) (Resp, error)) {
	mux.HandleFunc("POST "+path, rpc.Handler(func(r *http.Request, req *Req) (Resp, error) {
		t, err := handle[T](s, r, name)
		if err != nil {
			var zero Resp
			return zero, err
		}
		return f(t, r, req)
	}))
}

func (s *server) routes(mux *http.ServeMux) {
	route(mux, s, rpc.PathPoll, "a source", s.poll)
	route(mux, s, rpc.PathView, "a viewer", func(v adapter.Viewer, _ *http.Request, req *rpc.ViewRequest) (rpc.SnapshotResponse, error) {
		snap, err := rpc.Local(req.Snapshot)
		if err != nil {
			return rpc.SnapshotResponse{}, err
		}
		w, err := rpc.Encode(v.View(snap, req.Options))
		return rpc.SnapshotResponse{Snapshot: w}, err
	})
	route(mux, s, rpc.PathLastActed, "a baseliner", func(b adapter.Baseliner, r *http.Request, req *rpc.LastActedRequest) (rpc.LastActedResponse, error) {
		v, err := b.LastActed(r.Context(), req.Agent, req.Key)
		return rpc.LastActedResponse{Version: v}, err
	})
	route(mux, s, rpc.PathAcknowledge, "an acknowledger", func(a adapter.Acknowledger, r *http.Request, req *rpc.AcknowledgeRequest) (rpc.AcknowledgeResponse, error) {
		snap, err := rpc.Local(req.Snapshot)
		if err != nil {
			return rpc.AcknowledgeResponse{}, err
		}
		match, err := req.Regexp()
		if err != nil {
			return rpc.AcknowledgeResponse{}, fmt.Errorf("%w: %v", rpc.ErrBadRequest, err)
		}
		at, err := a.Acknowledge(r.Context(), snap, req.Since, match, req.Reaction)
		return rpc.AcknowledgeResponse{Acked: at, Error: rpc.ErrorOf(err)}, nil
	})
	route(mux, s, rpc.PathRunVars, "a source of run vars", func(v adapter.RunVars, _ *http.Request, req *rpc.RunVarsRequest) (rpc.RunVarsResponse, error) {
		snap, err := rpc.Local(req.Snapshot)
		if err != nil {
			return rpc.RunVarsResponse{}, err
		}
		return rpc.RunVarsResponse{Vars: v.RunVars(snap)}, nil
	})
	route(mux, s, rpc.PathEndDo, "an end actor", func(e adapter.EndActor, r *http.Request, req *rpc.DoRequest) (rpc.Empty, error) {
		snap, err := rpc.Local(req.Snapshot)
		if err != nil {
			return rpc.Empty{}, err
		}
		return rpc.Empty{}, e.Do(r.Context(), req.Action, req.Run, snap)
	})
	route(mux, s, rpc.PathNotify, "a notifier", func(n adapter.Notifier, r *http.Request, req *rpc.NotifyRequest) (rpc.Empty, error) {
		return rpc.Empty{}, n.Notify(r.Context(), req.To, req.Text)
	})
	route(mux, s, rpc.PathHandle, "an API", s.handleCall)
	route(mux, s, rpc.PathSettle, "an API", func(a adapter.API, r *http.Request, req *rpc.SettleRequest) (rpc.SettleResponse, error) {
		entries := make([]*adapter.AuditEntry, len(req.Entries))
		for i := range req.Entries {
			entries[i] = &req.Entries[i]
		}
		err := a.Settle(r.Context(), entries)
		return rpc.SettleResponse{Entries: req.Entries, Error: rpc.ErrorOf(err)}, nil
	})
	route(mux, s, rpc.PathPrepare, "a workspace", func(ws adapter.Workspace, r *http.Request, req *rpc.RunRequest) (rpc.PrepareResponse, error) {
		p, err := ws.Prepare(r.Context(), req.Run)
		return rpc.PrepareResponse{Patch: p}, err
	})
	route(mux, s, rpc.PathCleanup, "a workspace", func(ws adapter.Workspace, r *http.Request, req *rpc.RunRequest) (rpc.Empty, error) {
		return rpc.Empty{}, ws.Cleanup(r.Context(), req.Run)
	})
	route(mux, s, rpc.PathTick, "an upkeep", func(u adapter.Upkeep, r *http.Request, _ *rpc.Empty) (rpc.Empty, error) {
		return rpc.Empty{}, u.Tick(r.Context())
	})
	route(mux, s, rpc.PathReconcile, "an upkeep", func(u adapter.Upkeep, r *http.Request, _ *rpc.Empty) (rpc.Empty, error) {
		return rpc.Empty{}, u.Reconcile(r.Context())
	})
}

func (s *server) poll(src adapter.Source, r *http.Request, req *rpc.Watch) (rpc.PollResponse, error) {
	w := adapter.Watch{
		Kind: req.Kind, ClosedWithin: req.ClosedWithin, Agents: req.Agents, Refresh: req.Refresh,
		Options: req.Options, Now: req.Now,
	}
	var err error
	if w.Last, err = localAll(req.Last); err != nil {
		return rpc.PollResponse{}, err
	}
	if w.Closed, err = localAll(req.Closed); err != nil {
		return rpc.PollResponse{}, err
	}
	unfinished := map[core.SubjectKey]bool{}
	for _, k := range req.Unfinished {
		unfinished[k] = true
	}
	w.Unfinished = func(k core.SubjectKey) bool { return unfinished[k] }
	var resp rpc.PollResponse
	var mu sync.Mutex
	if req.Listed {
		w.Listed = func(scope string, agents []string) {
			mu.Lock()
			defer mu.Unlock()
			resp.Listed = append(resp.Listed, rpc.Listed{Scope: scope, Agents: slices.Clone(agents)})
		}
	}
	ctx := r.Context()
	if req.Budget > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, req.Budget)
		defer cancel()
	}
	changes, err := src.Poll(ctx, w)
	if ctx.Err() != nil && r.Context().Err() == nil {
		s.c.Log.Warn("adapter: poll ran out of its budget; the next poll goes on", "kind", w.Kind, "budget", req.Budget, "changes", len(changes))
	}
	resp.Error = rpc.ErrorOf(err)
	resp.Changes = []rpc.Change{}
	for _, c := range changes {
		nw, err := rpc.Encode(c.New)
		if err != nil {
			return rpc.PollResponse{}, err
		}
		resp.Changes = append(resp.Changes, rpc.Change{Key: c.Key, New: nw, Agents: c.Agents})
	}
	return resp, nil
}

// localAll is wires' snapshots by key.
func localAll(wires []rpc.Wire) (map[core.SubjectKey]core.Snapshot, error) {
	out := map[core.SubjectKey]core.Snapshot{}
	for _, l := range wires {
		snap, err := rpc.Local(l)
		if err != nil {
			return nil, err
		}
		out[l.Key] = snap
	}
	return out, nil
}

// handleCall runs Handle with a Ledger over the host API, seeded with the
// entry the core set; the entry goes back for the core to write.
func (s *server) handleCall(a adapter.API, r *http.Request, req *rpc.HandleRequest) (rpc.HandleResponse, error) {
	if s.c.Host == nil {
		return rpc.HandleResponse{}, fmt.Errorf("%w: no host API to log the call through", rpc.ErrNotImplemented)
	}
	log, err := s.c.Host.Ledger(req.CallID)
	if err != nil {
		return rpc.HandleResponse{}, err
	}
	*log.Entry() = req.Call.Entry
	c := req.Call
	resp, err := a.Handle(r.Context(), adapter.Call{
		Run: c.Run, Method: c.Method, Path: c.Path, RawPath: c.RawPath, RawQuery: c.RawQuery,
		Header: c.Header, Body: c.Body, Log: log,
	}, req.Grant)
	return rpc.HandleResponse{Response: resp, Entry: *log.Entry(), Error: rpc.ErrorOf(err)}, nil
}
