package adaptertest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// FullName is the name of a second fake adapter, unregistered, that has every
// capability and a kind with every schema type, for the RPC's tests. Its
// outside system is a Things.
const FullName = "full"

// KindThing is the full fake's one kind.
const KindThing core.SubjectKind = "thing"

// The full fake's actions and end action.
const (
	ActionRead  = "thing.read"
	ActionWrite = "thing.write"
	EndFinish   = FullName + ".finish"
)

// ThingSchema is what Thing.CEL emits: every type a schema has.
var ThingSchema = adapter.KindSchema{Kind: KindThing, Fields: map[string]adapter.Type{
	"id": adapter.String, "rev": adapter.Int, "done": adapter.Bool, "at": adapter.Timestamp,
	"ttl": adapter.Duration, "tags": adapter.ListOf(adapter.String), "counts": adapter.MapOf(adapter.Int),
	"owner": adapter.Object(map[string]adapter.Type{"login": adapter.String, "since": adapter.Timestamp}),
	"steps": adapter.ListOf(adapter.Object(map[string]adapter.Type{"name": adapter.String, "took": adapter.Duration})),
	"extra": adapter.Dyn,
}}

const thingType = "fake.thing"

func init() {
	core.RegisterSnapshot(thingType, func(b []byte) (core.Snapshot, error) {
		var t Thing
		err := json.Unmarshal(b, &t)
		return &t, err
	})
}

// Thing is the full fake's subject and snapshot.
type Thing struct {
	Origin   string
	ID       string
	Rev      int
	Done     bool // closed by the next Poll once it has no unfinished run
	At       time.Time
	TTL      time.Duration
	Tags     []string
	Counts   map[string]int
	Owner    string
	Steps    []Step
	Extra    any
	ClosedAt time.Time
}

// Step is one of a thing's steps.
type Step struct {
	Name string
	Took time.Duration
}

func (t *Thing) Key() core.SubjectKey {
	return core.SubjectKey{Origin: t.Origin, Kind: KindThing, ID: t.ID}
}
func (t *Thing) Type() string          { return thingType }
func (t *Thing) Version() string       { return strconv.Itoa(t.Rev) }
func (t *Thing) ActivityAt() time.Time { return t.At }
func (t *Thing) Open() bool            { return t.ClosedAt.IsZero() }
func (t *Thing) ClosedTime() time.Time { return t.ClosedAt }
func (t *Thing) Label() string         { return "thing " + t.ID }
func (t *Thing) URL() string           { return "https://things.example/" + t.ID }
func (t *Thing) Scope() string         { return "all" }
func (t *Thing) Author() string        { return t.Owner }

func (t *Thing) CEL() map[string]any {
	tags := make([]any, len(t.Tags))
	for i, s := range t.Tags {
		tags[i] = s
	}
	counts := map[string]any{}
	for k, n := range t.Counts {
		counts[k] = int64(n)
	}
	steps := make([]any, len(t.Steps))
	for i, s := range t.Steps {
		steps[i] = map[string]any{"name": s.Name, "took": s.Took}
	}
	return map[string]any{
		"id": t.ID, "rev": int64(t.Rev), "done": t.Done, "at": t.At.UTC(), "ttl": t.TTL, "tags": tags,
		"counts": counts, "owner": map[string]any{"login": t.Owner, "since": t.At.UTC()}, "steps": steps,
		"extra": t.Extra,
	}
}

func (t *Thing) clone() *Thing {
	c := *t
	c.Tags = slices.Clone(t.Tags)
	c.Counts = maps.Clone(t.Counts)
	c.Steps = slices.Clone(t.Steps)
	return &c
}

// Things is the full fake's outside system, which a test changes between
// calls and reads what the adapter did to it.
type Things struct {
	mu         sync.Mutex
	things     map[string]*Thing
	PollErr    error // what Poll returns with its changes
	notified   []string
	ticks      int
	reconciled int
}

// NewThings is a system holding things.
func NewThings(things ...*Thing) *Things {
	s := &Things{things: map[string]*Thing{}}
	for _, t := range things {
		s.Set(t)
	}
	return s
}

// Set adds or replaces a thing.
func (s *Things) Set(t *Thing) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.things[t.ID] = t.clone()
}

// Get is a copy of thing id, nil when there is none.
func (s *Things) Get(id string) *Thing {
	s.mu.Lock()
	defer s.mu.Unlock()
	if t := s.things[id]; t != nil {
		return t.clone()
	}
	return nil
}

// Notified lists each Notify as "to: text".
func (s *Things) Notified() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.notified)
}

// Upkeep is how many Ticks and Reconciles ran.
func (s *Things) Upkeep() (ticks, reconciled int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ticks, s.reconciled
}

// FullInfo is the full fake adapter over things. Its settings take a color
// (default blue); its actions are thing.read and thing.write, and its one
// scope own.
func FullInfo(things *Things) adapter.Info {
	return adapter.Info{
		Name:         FullName,
		Capabilities: []adapter.Capability{adapter.CapSource, adapter.CapAPI, adapter.CapWorkspace, adapter.CapUpkeep},
		Kinds:        []adapter.KindSchema{ThingSchema},
		EndActions:   map[string]adapter.EndAction{EndFinish: {Kind: KindThing, Grant: "thing.finish"}},
		Settings: func(s map[string]any, _ []string) (map[string]any, error) {
			out := maps.Clone(s)
			if out == nil {
				out = map[string]any{}
			}
			if _, ok := out["color"]; !ok {
				out["color"] = "blue"
			}
			if _, ok := out["color"].(string); !ok {
				return nil, errors.New("color: want a string")
			}
			return out, nil
		},
		// Alerts go to one of the connection's secret roles, as a Slack webhook.
		AlertTo: func(to string, d adapter.Definitions) error {
			if !slices.Contains(d.Secrets, to) {
				return fmt.Errorf("want one of the connection's secrets, got %q", to)
			}
			return nil
		},
		Actions: func(d adapter.Definitions) (adapter.Vocabulary, error) {
			var errs []error
			for _, name := range slices.Sorted(maps.Keys(d.Actions)) {
				if name != ActionRead && name != ActionWrite {
					errs = append(errs, fmt.Errorf("actions.%s: not an action of %s", name, FullName))
				}
			}
			return adapter.Vocabulary{
				Actions: map[string]adapter.ActionSpec{ActionRead: {Read: true}, ActionWrite: {}},
				Scopes:  map[string]adapter.ScopeSpec{"own": {}},
			}, errors.Join(errs...)
		},
		// A thing source takes one option, shade (default plain).
		Options: func(kind core.SubjectKind, _ time.Duration, o map[string]any) (map[string]any, error) {
			var errs []error
			out := map[string]any{"shade": "plain"}
			for _, k := range slices.Sorted(maps.Keys(o)) {
				if v, ok := o[k].(string); k == "shade" && ok {
					out[k] = v
				} else {
					errs = append(errs, fmt.Errorf("%s: not an option of a %s source", k, kind))
				}
			}
			return out, errors.Join(errs...)
		},
		Open: func(_ context.Context, c adapter.Connection) (any, error) {
			return &Full{Conn: c, Things: things}, nil
		},
	}
}

// Full is an open connection of the full fake.
type Full struct {
	Conn   adapter.Connection
	Things *Things
}

var (
	_ adapter.Source       = (*Full)(nil)
	_ adapter.Viewer       = (*Full)(nil)
	_ adapter.Baseliner    = (*Full)(nil)
	_ adapter.Acknowledger = (*Full)(nil)
	_ adapter.RunVars      = (*Full)(nil)
	_ adapter.EndActor     = (*Full)(nil)
	_ adapter.Notifier     = (*Full)(nil)
	_ adapter.API          = (*Full)(nil)
	_ adapter.Workspace    = (*Full)(nil)
	_ adapter.Upkeep       = (*Full)(nil)
)

func (f *Full) Kinds() []adapter.KindSchema { return []adapter.KindSchema{ThingSchema} }

// Poll lists every thing, all its agents watching, and closes a done thing
// once it has no unfinished run.
func (f *Full) Poll(_ context.Context, w adapter.Watch) ([]adapter.Change, error) {
	agents := slices.Sorted(maps.Keys(w.Agents))
	if w.Listed != nil {
		w.Listed("all", agents)
	}
	s := f.Things
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []adapter.Change
	for _, id := range slices.Sorted(maps.Keys(s.things)) {
		t := s.things[id]
		t.Origin = f.Conn.Name
		if t.Done && t.Open() && !w.Unfinished(t.Key()) {
			t.ClosedAt = w.Now
		}
		out = append(out, adapter.Change{Key: t.Key(), Old: w.Last[t.Key()], New: t.clone(), Agents: agents})
	}
	return out, s.PollErr
}

// View leaves the tags out for an agent with hide_tags.
func (f *Full) View(snap core.Snapshot, options map[string]any) core.Snapshot {
	t, ok := snap.(*Thing)
	if hide, _ := options["hide_tags"].(bool); !ok || !hide {
		return snap
	}
	c := t.clone()
	c.Tags = nil
	return c
}

// LastActed is the thing's version for agent "seen", none for any other.
func (f *Full) LastActed(_ context.Context, agent string, key core.SubjectKey) (string, error) {
	if t := f.Things.Get(key.ID); t != nil && agent == "seen" {
		return t.Version(), nil
	}
	return "", nil
}

// Acknowledge acknowledges a message a minute after since when match matches
// the label; reaction "fail" fails as a "full" alert.
func (f *Full) Acknowledge(_ context.Context, snap core.Snapshot, since time.Time, match *regexp.Regexp, reaction string) (time.Time, error) {
	if reaction == "fail" {
		return time.Time{}, &adapter.Alert{Kind: FullName, Err: errors.New("cannot react")}
	}
	if match.MatchString(snap.Label()) {
		return since.Add(time.Minute), nil
	}
	return time.Time{}, nil
}

// RunVars is the label, whether the connection was opened with a token
// secret, and its values' ttl duration.
func (f *Full) RunVars(snap core.Snapshot) map[string]string {
	vars := map[string]string{"label": snap.Label(), "token": strconv.FormatBool(len(f.Conn.Secrets["token"]) > 0)}
	if d, ok := f.Conn.Values["ttl"].(time.Duration); ok {
		vars["ttl"] = d.String()
	}
	return vars
}

// Do finishes the run's thing (marks it done), audited through the Host.
func (f *Full) Do(ctx context.Context, action string, run adapter.Run, _ core.Snapshot) error {
	if action != EndFinish {
		return fmt.Errorf("unknown end action %s", action)
	}
	if f.Conn.Host == nil {
		return errors.New("no host to audit through")
	}
	e := &core.AuditEntry{RunID: run.ID, Agent: run.Agent, Subject: run.Subject, Action: "thing.finish", Outcome: core.AuditOK}
	if err := f.Conn.Host.AppendAudit(ctx, e); err != nil {
		return err
	}
	t := f.Things.Get(run.Subject.ID)
	if t == nil {
		return fmt.Errorf("no thing %s", run.Subject.ID)
	}
	t.Done = true
	f.Things.Set(t)
	return nil
}

func (f *Full) Notify(_ context.Context, to, text string) error {
	if to == "" {
		return errors.New("no destination")
	}
	f.Things.mu.Lock()
	defer f.Things.mu.Unlock()
	f.Things.notified = append(f.Things.notified, to+": "+text)
	return nil
}

// Handle serves GET /things/<id> (thing.read) and POST /things/<id>
// (thing.write, which appends the body as a tag). A write whose body is "fail"
// leaves the outcome unknown; a Settle-Seq header settles that earlier entry
// of the run as ok.
func (f *Full) Handle(ctx context.Context, call adapter.Call, grant adapter.Grant) (adapter.Response, error) {
	e := call.Log.Entry()
	id, ok := strings.CutPrefix(call.Path, "/things/")
	action := map[string]string{http.MethodGet: ActionRead, http.MethodPost: ActionWrite}[call.Method]
	if !ok || action == "" {
		return refuse(e, "", "no such call")
	}
	e.Action = action
	acts := grant.Act
	if action == ActionRead {
		acts = grant.Read
	}
	if !slices.ContainsFunc(acts, func(a adapter.Act) bool { return a.Action == action }) {
		return refuse(e, action, "the grant does not allow "+action)
	}
	if err := call.Log.Count(ctx); err != nil {
		return refuse(e, action, err.Error())
	}
	if err := call.Log.Pending(ctx); err != nil {
		return adapter.Response{}, err
	}
	e.Marker = fmt.Sprintf("run=%d call=%d", e.RunID, e.Seq)
	if err := call.Log.Update(ctx); err != nil {
		return adapter.Response{}, err
	}
	if seq, err := strconv.Atoi(call.Header.Get("Settle-Seq")); err == nil {
		if err := call.Log.Settle(ctx, &core.AuditEntry{RunID: e.RunID, Seq: seq, Outcome: core.AuditOK}); err != nil {
			return adapter.Response{}, err
		}
	}
	t := f.Things.Get(id)
	if t == nil {
		e.Outcome, e.Status = core.AuditFailed, http.StatusNotFound
		return adapter.Response{Status: http.StatusNotFound, Action: action}, nil
	}
	if action == ActionWrite {
		if string(call.Body) == "fail" {
			e.Outcome, e.Reason = core.AuditUnknown, "the write timed out"
			return adapter.Response{}, errors.New("the write timed out")
		}
		t.Tags = append(t.Tags, string(call.Body))
		f.Things.Set(t)
	}
	body, _ := json.Marshal(t)
	e.Outcome, e.Status = core.AuditOK, http.StatusOK
	return adapter.Response{Status: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: body, Action: action}, nil
}

func refuse(e *core.AuditEntry, action, reason string) (adapter.Response, error) {
	e.Outcome, e.Reason = core.AuditRefused, reason
	body, _ := json.Marshal(core.Refusal{Refused: reason, Action: action})
	return adapter.Response{Status: http.StatusForbidden, Body: body, Action: action}, nil
}

// Settle settles every unknown entry as ok.
func (f *Full) Settle(_ context.Context, unknown []*adapter.AuditEntry) error {
	for _, e := range unknown {
		if e.Outcome == core.AuditUnknown {
			e.Outcome = core.AuditOK
		}
	}
	return nil
}

// Prepare names the run's thing in the pod's env, mounts its worktree, and
// has its commits authored as the thing's keeper.
func (f *Full) Prepare(_ context.Context, run adapter.Run) (adapter.PodPatch, error) {
	p := adapter.PodPatch{Env: map[string]string{"THING": run.Subject.ID}, Identity: &core.Identity{Name: "keeper", Email: "keeper@things.example"}}
	if run.Worktree != "" {
		p.Mounts = []adapter.Mount{{Source: run.Worktree}}
	}
	return p, nil
}

func (f *Full) Cleanup(context.Context, adapter.Run) error { return nil }

func (f *Full) Tick(ctx context.Context) error {
	f.Things.mu.Lock()
	defer f.Things.mu.Unlock()
	f.Things.ticks++
	return ctx.Err()
}

func (f *Full) Reconcile(context.Context) error {
	f.Things.mu.Lock()
	defer f.Things.mu.Unlock()
	f.Things.reconciled++
	return nil
}
