// Package conformance is the suite every adapter's tests run. It serves the
// adapter over the real RPC (serve and remote on httptest, see Start) and
// checks the boundary's contracts: Info is well formed, snapshots match their
// kind's schema, Poll lists, refreshes, and versions subjects as the core
// expects, API calls are classified, bound, and counted as the adapter's cases
// say, Workspace and Upkeep are safe to repeat and to cancel, and end actions
// and notifications work. Each adapter's test supplies its mock connection and
// its cases in a Config.
package conformance

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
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
	// Ends are the EndActor's cases, run after the polls; Notifies the
	// Notifier's. An adapter that is one must supply at least one.
	Ends     []End
	Notifies []Notify
}

// Poll is a pair of polls of one kind. The suite fills in the second's Last
// from the first's open subjects.
type Poll struct {
	Name  string
	Watch adapter.Watch
	// Between changes the mock connection between the polls; nil means no
	// change, so no version may move.
	Between func(t *testing.T)
	// Later moves the second poll's Now on by this much, for a source that
	// computes subjects from time; like Between, it is a change.
	Later time.Duration
	// Refresh has the second poll refresh every subject the first left open,
	// each of which it must then return.
	Refresh bool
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
	// Times makes the call this many times (0 means once), each counted in the
	// Host's audit against the grant's max: every one but the last must go
	// through, and the last decides Refused.
	Times int
}

// End is one end action the adapter must carry out on a run's subject, which
// one of the polls must have listed.
type End struct {
	Name   string
	Action string
	Run    adapter.Run
	// Check checks what Do did to the mock connection.
	Check func(t *testing.T)
}

// Notify is one notification the adapter must deliver.
type Notify struct {
	Name, To, Text string
	// Check checks that the mock connection got it.
	Check func(t *testing.T)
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
			if !slices.Contains(adapter.CapabilitiesOf(r.Handle), c) {
				t.Errorf("the open connection is not a %s, which Info lists", c)
			}
		}
		if _, ok := adapter.As[adapter.EndActor](r.Handle); len(cfg.Info.EndActions) > 0 && !ok {
			t.Error("the adapter declares end actions, but its connection is not an EndActor")
		}
	})
	seen := map[core.SubjectKey]core.Snapshot{}
	if src, ok := adapter.As[adapter.Source](r.Handle); ok {
		t.Run("source", func(t *testing.T) { testSource(t, cfg, src, seen) })
	}
	if a, ok := adapter.As[adapter.API](r.Handle); ok {
		t.Run("api", func(t *testing.T) { testAPI(t, cfg, a) })
	}
	if ws, ok := adapter.As[adapter.Workspace](r.Handle); ok {
		t.Run("workspace", func(t *testing.T) { testWorkspace(t, cfg, ws) })
	}
	if u, ok := adapter.As[adapter.Upkeep](r.Handle); ok {
		t.Run("upkeep", func(t *testing.T) { testUpkeep(t, u) })
	}
	if e, ok := adapter.As[adapter.EndActor](r.Handle); ok {
		t.Run("end", func(t *testing.T) { testEnd(t, cfg, e, seen) })
	}
	if n, ok := adapter.As[adapter.Notifier](r.Handle); ok {
		t.Run("notify", func(t *testing.T) { testNotify(t, cfg, n) })
	}
}

func testSource(t *testing.T, cfg Config, src adapter.Source, seen map[core.SubjectKey]core.Snapshot) {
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
				if c.New != nil && c.New.Open() {
					w.Last[c.Key] = c.New
				}
			}
			w.Now = w.Now.Add(p.Later)
			if p.Refresh {
				w.Refresh = slices.SortedFunc(maps.Keys(w.Last), func(a, b core.SubjectKey) int { return strings.Compare(a.String(), b.String()) })
			}
			second := poll(t, cfg, src, w, schema)
			for _, k := range w.Refresh {
				if !slices.ContainsFunc(second, func(c adapter.Change) bool { return c.Key == k }) {
					t.Errorf("%s: refreshed, but the poll did not return it", k)
				}
			}
			for _, c := range slices.Concat(first, second) {
				if c.New != nil {
					seen[c.Key] = c.New
				}
			}
			for _, c := range second {
				old := w.Last[c.Key]
				if c.Old != old {
					t.Errorf("%s: Old is not Last's snapshot", c.Key)
				}
				if p.Between == nil && p.Later == 0 && old != nil && c.New.Version() != old.Version() {
					t.Errorf("%s: version moved from %q to %q with no change", c.Key, old.Version(), c.New.Version())
				}
			}
			if v, ok := adapter.As[adapter.Viewer](src); ok {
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
		if !c.New.Open() && w.Last[c.Key] == nil && w.ClosedWithin == 0 {
			t.Errorf("%s: closed, not in Last, and listed by a poll of open subjects only", c.Key)
		}
		if !c.New.Open() && c.New.ClosedTime().IsZero() {
			t.Errorf("%s: closed with no closed time", c.Key)
		}
		if !slices.IsSorted(c.Agents) {
			t.Errorf("%s: agents %v are not sorted", c.Key, c.Agents)
		}
		for _, a := range c.Agents {
			if _, ok := w.Agents[a]; !ok {
				t.Errorf("%s: agent %s is not watching", c.Key, a)
			}
		}
		// A built-in's subjects are new by nature: no first sight waits on when
		// an agent started watching, so it need not list scopes.
		if _, ok := listed[c.New.Scope()]; !ok && !cfg.Info.Builtin {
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
			if c.Call.Run == nil {
				t.Fatal("the case has no run")
			}
			for i := range max(c.Times, 1) {
				last := i == max(c.Times, 1)-1
				callOnce(t, cfg, a, c, c.Refused && last)
			}
		})
	}
}

// callOnce makes c's call once, as api-proxy does: with a Ledger that counts
// and logs it, and records its entry once Handle returns.
func callOnce(t *testing.T, cfg Config, a adapter.API, c Call, refused bool) {
	t.Helper()
	ctx := context.Background()
	run := c.Call.Run
	log := &ledger{Ledger: adaptertest.Ledger{Host: cfg.Host, E: core.AuditEntry{
		RunID: run.ID, At: time.Now(), Agent: run.Agent, Subject: run.Subject, Method: c.Call.Method, Path: c.Call.Path,
	}}, grant: c.Grant}
	call := c.Call
	call.Log = log
	resp, err := a.Handle(ctx, call, c.Grant)
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if resp.Action != c.Action || log.E.Action != c.Action {
		t.Errorf("classified as %q (entry %q), want %q", resp.Action, log.E.Action, c.Action)
	}
	if log.E.Outcome == "" || log.E.Outcome == core.AuditPending {
		t.Errorf("answered %d without an outcome", resp.Status)
	}
	if got := log.E.Outcome == core.AuditRefused; got != refused {
		t.Errorf("refused is %v (%d %s: %s), want %v", got, resp.Status, log.E.Outcome, log.E.Reason, refused)
	}
	calls := log.Calls()
	pending := slices.Index(calls, "pending")
	if refused && pending >= 0 {
		t.Errorf("a refused call was logged as pending: %v", calls)
	}
	if !refused && (!slices.Contains(calls, "count") || (pending >= 0 && !slices.Contains(calls[:pending], "count"))) {
		t.Errorf("an allowed call must be counted before it is logged pending and sent: %v", calls)
	}
	if err := log.record(ctx); err != nil {
		t.Errorf("recording the call: %v", err)
	}
}

// ledger is api-proxy's Ledger for one call: Count counts the run's calls of
// the entry's action in the Host's audit against the grant's max.
type ledger struct {
	adaptertest.Ledger
	grant    adapter.Grant
	appended bool
}

func (l *ledger) Count(ctx context.Context) error {
	if err := l.Ledger.Count(ctx); err != nil {
		return err
	}
	limit := 0
	for _, a := range slices.Concat(l.grant.Read, l.grant.Act) {
		if a.Action == l.E.Action {
			limit = a.Max
		}
	}
	if limit == 0 {
		return nil
	}
	entries, err := l.Host.RunAudit(ctx, l.E.RunID)
	if err != nil {
		return err
	}
	used := 0
	for _, e := range entries {
		if e.Action == l.E.Action && (e.Outcome == core.AuditOK || e.Outcome == core.AuditPending || e.Outcome == core.AuditUnknown) {
			used++
		}
	}
	if used >= limit {
		return fmt.Errorf("%s may succeed %d times per run, and has", l.E.Action, limit)
	}
	return nil
}

func (l *ledger) Pending(ctx context.Context) error {
	err := l.Ledger.Pending(ctx)
	l.appended = err == nil
	return err
}

// record writes the entry as api-proxy does after Handle: again if Pending
// wrote it, else for the first time.
func (l *ledger) record(ctx context.Context) error {
	if l.appended {
		return l.Host.SettleAudit(ctx, &l.E)
	}
	return l.Host.AppendAudit(ctx, &l.E)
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

func testUpkeep(t *testing.T, u adapter.Upkeep) {
	ctx := context.Background()
	for range 2 {
		if err := u.Reconcile(ctx); err != nil {
			t.Errorf("Reconcile: %v", err)
		}
		if err := u.Tick(ctx); err != nil {
			t.Errorf("Tick: %v", err)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = u.Tick(canceled) // an error is fine; hanging is not
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("Tick did not return on a canceled context")
	}
}

func testEnd(t *testing.T, cfg Config, e adapter.EndActor, seen map[core.SubjectKey]core.Snapshot) {
	if len(cfg.Ends) == 0 && len(cfg.Info.EndActions) > 0 {
		t.Error("the adapter has end actions, but the Config has no End case")
	}
	ctx := context.Background()
	for _, c := range cfg.Ends {
		t.Run(c.Name, func(t *testing.T) {
			if _, ok := cfg.Info.EndActions[c.Action]; !ok {
				t.Fatalf("%s is not in Info.EndActions", c.Action)
			}
			snap := seen[c.Run.Subject]
			if snap == nil {
				t.Fatalf("no poll listed %s", c.Run.Subject)
			}
			if err := e.Do(ctx, c.Action, c.Run, snap); err != nil {
				t.Fatalf("Do: %v", err)
			}
			if c.Check != nil {
				c.Check(t)
			}
			if err := e.Do(ctx, cfg.Info.Name+".no_such_action", c.Run, snap); err == nil {
				t.Error("Do of an unknown end action did not fail")
			}
		})
	}
}

func testNotify(t *testing.T, cfg Config, n adapter.Notifier) {
	if len(cfg.Notifies) == 0 {
		t.Error("the adapter is a Notifier, but the Config has no Notify case")
	}
	for _, c := range cfg.Notifies {
		t.Run(c.Name, func(t *testing.T) {
			if err := n.Notify(context.Background(), c.To, c.Text); err != nil {
				t.Fatalf("Notify: %v", err)
			}
			if c.Check != nil {
				c.Check(t)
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
