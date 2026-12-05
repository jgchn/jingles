// Package conformance is the suite every adapter's tests run. It serves the
// adapter over the real RPC (serve and remote on httptest, see Start) and
// checks the boundary's contracts: Info is well formed, snapshots match their
// kind's schema, Poll lists and versions subjects as the core expects, API
// calls are classified and bound as the adapter's cases say, and Workspace and
// Upkeep are safe to repeat. Each adapter's test supplies its mock connection
// and its cases in a Config.
package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

// Config is one adapter's run of the suite.
type Config struct {
	// Info is the adapter as its main serves it, opened over its mock
	// connection.
	Info adapter.Info
	// Connection is what the suite opens; its Secrets are mounted as files.
	Connection adapter.Connection
	// Host is the controller's services; nil means an empty adaptertest.Host.
	Host adapter.Host
	// Polls are the source's cases; none polls each kind once with no agents.
	Polls []Poll
	// Calls are the API's cases.
	Calls []Call
	// Runs are the Workspace's cases.
	Runs []adapter.Run
}

// Poll is a pair of polls of one kind. The suite fills in the second's Last
// from the first's open subjects.
type Poll struct {
	Name  string
	Watch adapter.Watch
	// Between changes the mock connection between the polls; nil means no
	// change, so no version may move.
	Between func(t *testing.T)
	// Check, when set, checks what the polls returned beyond the suite's checks.
	Check func(t *testing.T, first, second []adapter.Change)
}

// Call is one API call and the decision the adapter must make on it.
type Call struct {
	Name  string
	Call  adapter.Call // its Log is the suite's
	Grant adapter.Grant
	// Action is what the call must be classified as, "" for nothing.
	Action string
	// Refused says the grant must not let it through.
	Refused bool
}

// Run runs the suite.
func Run(t *testing.T, cfg Config) {
	if cfg.Host == nil {
		cfg.Host = adaptertest.NewHost()
	}
	if err := rpc.InfoOf(cfg.Info).Validate(); err != nil {
		t.Fatalf("Info: %v", err)
	}
	r := Start(t, cfg.Info, cfg.Connection, cfg.Host)
	ctx := context.Background()
	t.Run("info", func(t *testing.T) {
		info, err := r.Client.Info(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got, want := mustJSON(t, info), mustJSON(t, rpc.InfoOf(cfg.Info)); got != want {
			t.Errorf("/v1/info is\n%s\nwant\n%s", got, want)
		}
		for _, c := range cfg.Info.Capabilities {
			if !has(r.Handle, c) {
				t.Errorf("the open connection is not a %s, which Info lists", c)
			}
		}
		if _, ok := r.Handle.(adapter.EndActor); len(cfg.Info.EndActions) > 0 && !ok {
			t.Error("the adapter declares end actions, but its connection is not an EndActor")
		}
	})
	if src, ok := r.Handle.(adapter.Source); ok {
		t.Run("source", func(t *testing.T) { testSource(t, cfg, src) })
	}
	if a, ok := r.Handle.(adapter.API); ok {
		t.Run("api", func(t *testing.T) { testAPI(t, cfg, a) })
	}
	if ws, ok := r.Handle.(adapter.Workspace); ok {
		t.Run("workspace", func(t *testing.T) { testWorkspace(t, cfg, ws) })
	}
	if u, ok := r.Handle.(adapter.Upkeep); ok {
		t.Run("upkeep", func(t *testing.T) {
			if err := u.Reconcile(ctx); err != nil {
				t.Errorf("Reconcile: %v", err)
			}
			for range 2 {
				if err := u.Tick(ctx); err != nil {
					t.Errorf("Tick: %v", err)
				}
			}
		})
	}
}

func has(h any, c adapter.Capability) bool {
	var ok bool
	switch c {
	case adapter.CapSource:
		_, ok = h.(adapter.Source)
	case adapter.CapAPI:
		_, ok = h.(adapter.API)
	case adapter.CapWorkspace:
		_, ok = h.(adapter.Workspace)
	case adapter.CapUpkeep:
		_, ok = h.(adapter.Upkeep)
	}
	return ok
}

func testSource(t *testing.T, cfg Config, src adapter.Source) {
	if !reflect.DeepEqual(src.Kinds(), cfg.Info.Kinds) {
		t.Errorf("Kinds() is not Info.Kinds")
	}
	polls := cfg.Polls
	if len(polls) == 0 {
		for _, k := range cfg.Info.Kinds {
			polls = append(polls, Poll{Name: string(k.Kind), Watch: adapter.Watch{Kind: k.Kind}})
		}
	}
	for _, p := range polls {
		t.Run(p.Name, func(t *testing.T) {
			schema, ok := cfg.Info.Kind(p.Watch.Kind)
			if !ok {
				t.Fatalf("kind %q is not in Info.Kinds", p.Watch.Kind)
			}
			w := p.Watch
			if w.Unfinished == nil {
				w.Unfinished = func(core.SubjectKey) bool { return false }
			}
			w.Last = nil
			first := poll(t, cfg, src, w, schema)
			if p.Between != nil {
				p.Between(t)
			}
			w.Last = map[core.SubjectKey]core.Snapshot{}
			for _, c := range first {
				if c.New.Open() {
					w.Last[c.Key] = c.New
				}
			}
			second := poll(t, cfg, src, w, schema)
			for _, c := range second {
				old := w.Last[c.Key]
				if c.Old != old {
					t.Errorf("%s: Old is not Last's snapshot", c.Key)
				}
				if p.Between == nil && old != nil && c.New.Version() != old.Version() {
					t.Errorf("%s: version moved from %q to %q with no change", c.Key, old.Version(), c.New.Version())
				}
			}
			if v, ok := src.(adapter.Viewer); ok {
				for _, c := range second {
					if got := v.View(c.New, nil); got == nil || got.Key() != c.Key {
						t.Errorf("%s: View with no options is another subject", c.Key)
					} else {
						checkCEL(t, c.Key.String(), schema.Type(), got.CEL())
					}
				}
			}
			if p.Check != nil {
				p.Check(t, first, second)
			}
		})
	}
}

// poll polls once and checks what any Poll must return.
func poll(t *testing.T, cfg Config, src adapter.Source, w adapter.Watch, schema adapter.KindSchema) []adapter.Change {
	t.Helper()
	listed := map[string][]string{}
	w.Listed = func(scope string, agents []string) { listed[scope] = agents }
	changes, err := src.Poll(context.Background(), w)
	if err != nil {
		t.Errorf("Poll: %v", err)
	}
	for _, c := range changes {
		if c.New == nil || c.New.Key() != c.Key {
			t.Errorf("%s: New is not that subject", c.Key)
			continue
		}
		if c.Key.Kind != w.Kind || c.Key.Origin != cfg.Connection.Name {
			t.Errorf("%s: want kind %s on %s", c.Key, w.Kind, cfg.Connection.Name)
		}
		if w.Last[c.Key] == nil && c.Old != nil {
			t.Errorf("%s: Old is set, but the subject is not in Last", c.Key)
		}
		if !slices.IsSorted(c.Agents) {
			t.Errorf("%s: agents %v are not sorted", c.Key, c.Agents)
		}
		for _, a := range c.Agents {
			if _, ok := w.Agents[a]; !ok {
				t.Errorf("%s: agent %s is not watching", c.Key, a)
			}
		}
		if _, ok := listed[c.New.Scope()]; !ok {
			t.Errorf("%s: its scope %q was not listed", c.Key, c.New.Scope())
		}
		checkCEL(t, c.Key.String(), schema.Type(), c.New.CEL())
	}
	return changes
}

// checkCEL checks that v, a snapshot's CEL, has only fields its schema has,
// each of the Go type CEL is given for it.
func checkCEL(t *testing.T, path string, typ adapter.Type, v any) {
	t.Helper()
	for _, err := range celErrors(path, typ, v) {
		t.Error(err)
	}
}

func celErrors(path string, typ adapter.Type, v any) []error {
	if v == nil {
		return nil
	}
	var errs []error
	ok := true
	switch typ.Kind {
	case adapter.KindString:
		_, ok = v.(string)
	case adapter.KindBool:
		_, ok = v.(bool)
	case adapter.KindInt:
		_, ok = v.(int64)
	case adapter.KindTimestamp:
		_, ok = v.(time.Time)
	case adapter.KindDuration:
		_, ok = v.(time.Duration)
	case adapter.KindList:
		var l []any
		if l, ok = v.([]any); ok {
			for i, e := range l {
				errs = append(errs, celErrors(fmt.Sprintf("%s[%d]", path, i), *typ.Elem, e)...)
			}
		}
	case adapter.KindMap, adapter.KindObject:
		var m map[string]any
		if m, ok = v.(map[string]any); ok {
			for _, k := range slices.Sorted(maps.Keys(m)) {
				ft := typ.Elem
				if typ.Kind == adapter.KindObject {
					f, known := typ.Fields[k]
					if !known {
						errs = append(errs, fmt.Errorf("%s.%s: not in the schema", path, k))
						continue
					}
					ft = &f
				}
				errs = append(errs, celErrors(path+"."+k, *ft, m[k])...)
			}
		}
	}
	if !ok {
		errs = append(errs, fmt.Errorf("%s: want %s, got %T", path, typ.Kind, v))
	}
	return errs
}

func testAPI(t *testing.T, cfg Config, a adapter.API) {
	for _, c := range cfg.Calls {
		t.Run(c.Name, func(t *testing.T) {
			run := c.Call.Run
			if run == nil {
				t.Fatal("the case has no run")
			}
			log := &adaptertest.Ledger{Host: cfg.Host, E: core.AuditEntry{
				RunID: run.ID, At: time.Now(), Agent: run.Agent, Subject: run.Subject, Method: c.Call.Method, Path: c.Call.Path,
			}}
			call := c.Call
			call.Log = log
			resp, err := a.Handle(context.Background(), call, c.Grant)
			if err != nil {
				t.Fatalf("Handle: %v", err)
			}
			if resp.Action != c.Action || log.E.Action != c.Action {
				t.Errorf("classified as %q (entry %q), want %q", resp.Action, log.E.Action, c.Action)
			}
			if refused := log.E.Outcome == core.AuditRefused; refused != c.Refused {
				t.Errorf("refused is %v (%s), want %v", refused, log.E.Reason, c.Refused)
			}
			calls := log.Calls()
			pending := slices.Index(calls, "pending")
			if c.Refused && pending >= 0 {
				t.Errorf("a refused call was logged as pending: %v", calls)
			}
			if !c.Refused && (pending < 0 || !slices.Contains(calls[:pending], "count") || log.E.Seq == 0) {
				t.Errorf("an allowed call must be counted, then logged pending, before it is sent: %v", calls)
			}
		})
	}
}

func testWorkspace(t *testing.T, cfg Config, ws adapter.Workspace) {
	ctx := context.Background()
	for _, run := range cfg.Runs {
		t.Run(fmt.Sprint(run.ID), func(t *testing.T) {
			if err := ws.Cleanup(ctx, run); err != nil {
				t.Errorf("Cleanup before Prepare: %v", err)
			}
			p1, err := ws.Prepare(ctx, run)
			if err != nil {
				t.Fatalf("Prepare: %v", err)
			}
			p2, err := ws.Prepare(ctx, run)
			if err != nil || !reflect.DeepEqual(p1, p2) {
				t.Errorf("Prepare again is %+v, %v; want %+v", p2, err, p1)
			}
			for range 2 {
				if err := ws.Cleanup(ctx, run); err != nil {
					t.Errorf("Cleanup: %v", err)
				}
			}
		})
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
