package remote_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/conformance"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/remote"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapterkit/serve"
)

var now = time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)

func conn() adapter.Connection {
	return adapter.Connection{
		Name: adaptertest.FullName, Settings: map[string]any{"color": "red"},
		Values:  map[string]any{"ttl": 90 * time.Minute},
		Secrets: map[string][]byte{"token": []byte("s3cret\n")},
		Grants:  map[string]adapter.Grant{"bot": {Agent: "bot"}},
	}
}

func thing(id string) *adaptertest.Thing {
	return &adaptertest.Thing{ID: id, Rev: 1, At: now, TTL: time.Hour, Tags: []string{"t"}, Counts: map[string]int{"n": 1}}
}

func start(t *testing.T, things *adaptertest.Things) (*conformance.Remote, *adaptertest.Host) {
	host := adaptertest.NewHost()
	return conformance.Start(t, adaptertest.FullInfo(things), conn(), host), host
}

func TestHandleHasExactlyTheReportedCapabilities(t *testing.T) {
	r, _ := start(t, adaptertest.NewThings())
	h := r.Handle
	if got := adapter.CapabilitiesOf(h); !reflect.DeepEqual(got, adapter.Capabilities) {
		t.Errorf("the full fake's handle has %v, want every capability", got)
	}
	if !is[adapter.Source](h) || !is[adapter.Viewer](h) || !is[adapter.Notifier](h) || !is[adapter.Upkeep](h) {
		t.Error("the full fake's handle is not asked as what it has")
	}

	// An adapter with only an API gives a handle with only an API, though its
	// type has every method.
	info := adapter.Info{Name: "only", Capabilities: []adapter.Capability{adapter.CapAPI},
		Open: func(context.Context, adapter.Connection) (any, error) { return apiOnly{}, nil }}
	h = conformance.Start(t, info, adapter.Connection{Name: "only"}, nil).Handle
	if got := adapter.CapabilitiesOf(h); !reflect.DeepEqual(got, []adapter.Capability{adapter.CapAPI}) {
		t.Errorf("the API-only handle has %v", got)
	}
	if !is[adapter.API](h) || is[adapter.Source](h) || is[adapter.Notifier](h) || is[adapter.Upkeep](h) {
		t.Errorf("handle %T is not exactly an API", h)
	}
	if _, ok := h.(adapter.Source); !ok {
		t.Error("the handle's type should have every method; As tells what it has")
	}
}

func is[T any](h any) bool { _, ok := adapter.As[T](h); return ok }

// must is h as T, which the test needs it to have.
func must[T any](t *testing.T, h any) T {
	t.Helper()
	v, ok := adapter.As[T](h)
	if !ok {
		t.Fatalf("handle %T is not a %T", h, (*T)(nil))
	}
	return v
}

type apiOnly struct{}

func (apiOnly) Handle(context.Context, adapter.Call, adapter.Grant) (adapter.Response, error) {
	return adapter.Response{Status: http.StatusTeapot}, nil
}
func (apiOnly) Settle(context.Context, []*adapter.AuditEntry) error { return nil }

func TestInfoAndCheck(t *testing.T) {
	r, _ := start(t, adaptertest.NewThings())
	ctx := context.Background()
	info, err := r.Client.Info(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if info.Name != adaptertest.FullName || info.InterfaceVersion != rpc.InterfaceVersion || !info.ChecksSettings || !info.ChecksActions || !info.ChecksOptions || !info.ChecksAlertTo ||
		!reflect.DeepEqual(info.Kinds, []adapter.KindSchema{adaptertest.ThingSchema}) || info.EndActions[adaptertest.EndFinish].Grant != "thing.finish" {
		t.Errorf("info is %+v", info)
	}
	defs := adapter.Definitions{Actions: map[string]json.RawMessage{adaptertest.ActionRead: json.RawMessage(`{}`)}}
	resp, err := r.Client.Check(ctx, rpc.CheckRequestOf(map[string]any{}, nil, defs))
	if err != nil {
		t.Fatal(err)
	}
	if v := resp.Vocabulary; resp.Settings["color"] != "blue" || v == nil || !v.Actions[adaptertest.ActionRead].Read || v.Actions[adaptertest.ActionWrite].Read || len(v.Scopes) != 1 {
		t.Errorf("check is %+v", resp)
	}
	// Every problem is its own part of the error, settings' and definitions'.
	defs.Actions["thing.burn"] = json.RawMessage(`{}`)
	defs.Actions["thing.melt"] = json.RawMessage(`{}`)
	_, err = r.Client.Check(ctx, rpc.CheckRequestOf(map[string]any{"color": 3}, nil, defs))
	if parts, ok := err.(interface{ Unwrap() []error }); !ok || len(parts.Unwrap()) != 3 || !strings.Contains(err.Error(), "actions.thing.burn:") {
		t.Errorf("bad settings and actions: %v", err)
	}

	// alerts.to is checked against the definitions, and only when given.
	defs = adapter.Definitions{Secrets: []string{"room"}}
	req := rpc.CheckRequestOf(map[string]any{}, nil, defs)
	req.AlertTo = "room"
	if _, err := r.Client.Check(ctx, req); err != nil {
		t.Errorf("alerts.to room: %v", err)
	}
	req.AlertTo = "hall"
	if _, err := r.Client.Check(ctx, req); err == nil || !strings.Contains(err.Error(), `alerts.to: want one of the connection's secrets, got "hall"`) {
		t.Errorf("alerts.to hall: %v", err)
	}

	opts, err := r.Client.Options(ctx, rpc.OptionsRequest{Kind: adaptertest.KindThing, Every: time.Minute, Options: map[string]any{}})
	if err != nil || !reflect.DeepEqual(opts, map[string]any{"shade": "plain"}) {
		t.Errorf("options %v, %v", opts, err)
	}
	_, err = r.Client.Options(ctx, rpc.OptionsRequest{Kind: adaptertest.KindThing, Options: map[string]any{"shade": 1, "tint": "x"}})
	if parts, ok := err.(interface{ Unwrap() []error }); !ok || len(parts.Unwrap()) != 2 || !strings.Contains(err.Error(), "tint: not an option") {
		t.Errorf("bad options: %v", err)
	}
}

func TestSourceRoundTrip(t *testing.T) {
	things := adaptertest.NewThings(thing("a"), thing("b"))
	r, _ := start(t, things)
	src := must[adapter.Source](t, r.Handle)
	ctx := context.Background()
	var listed []string
	w := adapter.Watch{
		Kind: adaptertest.KindThing, Agents: map[string]adapter.Grant{"bot": {Agent: "bot"}, "alf": {Agent: "alf"}}, Now: now,
		Listed:     func(scope string, agents []string) { listed = append(listed, scope+":"+strings.Join(agents, ",")) },
		Unfinished: func(k core.SubjectKey) bool { return k.ID == "b" },
	}
	first, err := src.Poll(ctx, w)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 2 || first[0].Old != nil || !slices.Equal(first[0].Agents, []string{"alf", "bot"}) || !slices.Equal(listed, []string{"all:alf,bot"}) {
		t.Fatalf("first poll %+v, listed %v", first, listed)
	}
	if ttl := first[0].New.CEL()["ttl"]; ttl != time.Hour {
		t.Errorf("ttl is %#v", ttl)
	}
	// Both are done; only a, with no unfinished run, closes.
	for _, id := range []string{"a", "b"} {
		th := things.Get(id)
		th.Done = true
		things.Set(th)
	}
	w.Last = map[core.SubjectKey]core.Snapshot{first[0].Key: first[0].New, first[1].Key: first[1].New}
	things.PollErr = errors.Join(&adapter.Alert{Kind: "full_auth", Err: errors.New("denied")}, errors.New("flaky"))
	second, err := src.Poll(ctx, w)
	if len(second) != 2 || second[0].Old != first[0].New || second[0].New.Open() || !second[1].New.Open() {
		t.Errorf("second poll %+v", second)
	}
	var a *adapter.Alert
	if parts := err.(interface{ Unwrap() []error }).Unwrap(); !errors.As(err, &a) || a.Kind != "full_auth" || len(parts) != 2 {
		t.Errorf("poll error %v", err)
	}

	snap := second[1].New
	if v := must[adapter.Viewer](t, r.Handle).View(snap, map[string]any{"hide_tags": true}); len(v.CEL()["tags"].([]any)) != 0 {
		t.Errorf("view kept tags: %v", v.CEL())
	}
	if v := must[adapter.Viewer](t, r.Handle).View(snap, nil); !reflect.DeepEqual(v.CEL(), snap.CEL()) {
		t.Error("view with no options changed the snapshot")
	}
	if v, err := must[adapter.Baseliner](t, r.Handle).LastActed(ctx, "seen", snap.Key()); err != nil || v != "1" {
		t.Errorf("last acted %q, %v", v, err)
	}
	ack := must[adapter.Acknowledger](t, r.Handle)
	if at, err := ack.Acknowledge(ctx, snap, now, regexp.MustCompile(`^thing b$`), "eyes"); err != nil || !at.Equal(now.Add(time.Minute)) {
		t.Errorf("acknowledge %v, %v", at, err)
	}
	if _, err := ack.Acknowledge(ctx, snap, now, regexp.MustCompile(`.`), "fail"); !errors.As(err, &a) || a.Kind != adaptertest.FullName {
		t.Errorf("acknowledge error %v", err)
	}
	// The adapter read its token from the mounted Secret, and its values kept
	// their types.
	if vars := must[adapter.RunVars](t, r.Handle).RunVars(snap); vars["label"] != "thing b" || vars["token"] != "true" || vars["ttl"] != "1h30m0s" {
		t.Errorf("run vars %v", vars)
	}
}

func TestEndNotifyWorkspaceUpkeep(t *testing.T) {
	things := adaptertest.NewThings(thing("a"))
	r, host := start(t, things)
	ctx := context.Background()
	run := adapter.Run{ID: 7, Agent: "bot", Subject: core.SubjectKey{Origin: adaptertest.FullName, Kind: adaptertest.KindThing, ID: "a"}, Worktree: "/wt/7"}
	th := things.Get("a")
	th.Origin = adaptertest.FullName
	if err := must[adapter.EndActor](t, r.Handle).Do(ctx, adaptertest.EndFinish, run, th); err != nil {
		t.Fatal(err)
	}
	if !things.Get("a").Done {
		t.Error("the end action did not finish the thing")
	}
	// The adapter audited it through the host API.
	if audit := host.Audit(); len(audit) != 1 || audit[0].Action != "thing.finish" || audit[0].Seq != 1 {
		t.Errorf("audit %+v", audit)
	}
	n := must[adapter.Notifier](t, r.Handle)
	if err := n.Notify(ctx, "room", "hello"); err != nil || !slices.Equal(things.Notified(), []string{"room: hello"}) {
		t.Errorf("notify %v, %v", err, things.Notified())
	}
	if err := n.Notify(ctx, "", "x"); err == nil || err.Error() != "no destination" {
		t.Errorf("notify error %v", err)
	}
	ws := must[adapter.Workspace](t, r.Handle)
	p, err := ws.Prepare(ctx, run)
	if err != nil || p.Env["THING"] != "a" || len(p.Mounts) != 1 || p.Mounts[0].Source != "/wt/7" || p.Identity == nil || p.Identity.Email != "keeper@things.example" {
		t.Errorf("prepare %+v, %v", p, err)
	}
	if err := ws.Cleanup(ctx, run); err != nil {
		t.Error(err)
	}
	u := must[adapter.Upkeep](t, r.Handle)
	if err := errors.Join(u.Reconcile(ctx), u.Tick(ctx), u.Tick(ctx)); err != nil {
		t.Fatal(err)
	}
	if ticks, rec := things.Upkeep(); ticks != 2 || rec != 1 {
		t.Errorf("ticks %d, reconciles %d", ticks, rec)
	}
}

// Handle reaches the call's Ledger through the host API while it runs, and the
// entry comes back as the adapter left it.
func TestHandleLedger(t *testing.T) {
	things := adaptertest.NewThings(thing("a"))
	r, host := start(t, things)
	api := must[adapter.API](t, r.Handle)
	ctx := context.Background()
	run := &core.Run{ID: 9, Agent: "bot", Subject: core.SubjectKey{Origin: adaptertest.FullName, Kind: adaptertest.KindThing, ID: "a"}}
	grant := adapter.Grant{Agent: "bot", Act: []adapter.Act{{Action: adaptertest.ActionWrite}}}
	newCall := func(body string, header http.Header) (adapter.Call, *adaptertest.Ledger) {
		log := &adaptertest.Ledger{Host: host, E: core.AuditEntry{RunID: run.ID, Agent: run.Agent, Subject: run.Subject, Method: http.MethodPost, Path: "/things/a"}}
		return adapter.Call{Run: run, Method: http.MethodPost, Path: "/things/a", Header: header, Body: []byte(body), Log: log}, log
	}

	call, log := newCall("new tag", nil)
	resp, err := api.Handle(ctx, call, grant)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Status != http.StatusOK || resp.Action != adaptertest.ActionWrite || !slices.Contains(things.Get("a").Tags, "new tag") {
		t.Errorf("response %+v", resp)
	}
	if e := log.E; e.Seq != 1 || e.Outcome != core.AuditOK || e.Marker != "run=9 call=1" || e.Action != adaptertest.ActionWrite {
		t.Errorf("entry %+v", e)
	}
	if !slices.Equal(log.Calls(), []string{"count", "pending", "update"}) {
		t.Errorf("ledger calls %v", log.Calls())
	}
	if audit := host.Audit(); len(audit) != 1 || audit[0].Marker != "run=9 call=1" {
		t.Errorf("audit %+v", audit)
	}

	// The outcome unknown: an error, and the entry for Settle; this call also
	// settles the first.
	call, log = newCall("fail", http.Header{"Settle-Seq": {"1"}})
	if _, err := api.Handle(ctx, call, grant); err == nil {
		t.Error("no error for an unknown outcome")
	}
	if log.E.Outcome != core.AuditUnknown || log.E.Seq != 2 || !slices.Contains(log.Calls(), "settle") {
		t.Errorf("entry %+v, calls %v", log.E, log.Calls())
	}
	unknown := []*adapter.AuditEntry{&log.E}
	if err := api.Settle(ctx, unknown); err != nil || unknown[0].Outcome != core.AuditOK || unknown[0].Seq != 2 {
		t.Errorf("settle %+v, %v", unknown[0], err)
	}

	// Refused: no Ledger write, and a Count refusal refuses too.
	call, log = newCall("x", nil)
	if resp, err := api.Handle(ctx, call, adapter.Grant{Agent: "bot"}); err != nil || resp.Status != http.StatusForbidden || log.E.Outcome != core.AuditRefused || len(log.Calls()) != 0 {
		t.Errorf("refused %+v %+v %v", resp, log.E, err)
	}
	call, log = newCall("x", nil)
	log.CountErr = errors.New("thing.write may succeed 1 times per run, and has")
	if _, err := api.Handle(ctx, call, grant); err != nil || log.E.Outcome != core.AuditRefused || !strings.Contains(log.E.Reason, "1 times") {
		t.Errorf("count refusal %+v, %v", log.E, err)
	}
}

// An adapter cannot move its call's entry to another connection: the Ledger
// and the entry handed back keep the call's method and path.
func TestHandleKeepsTheEntrysPath(t *testing.T) {
	info := adapter.Info{Name: "only", Capabilities: []adapter.Capability{adapter.CapAPI},
		Open: func(context.Context, adapter.Connection) (any, error) { return pathRewriter{}, nil }}
	host := adaptertest.NewHost()
	api := must[adapter.API](t, conformance.Start(t, info, adapter.Connection{Name: "only"}, host).Handle)
	run := &core.Run{ID: 9, Agent: "bot", Subject: core.SubjectKey{Origin: "only", Kind: adaptertest.KindThing, ID: "a"}}
	log := &adaptertest.Ledger{Host: host, E: core.AuditEntry{RunID: run.ID, Agent: run.Agent, Subject: run.Subject, Method: http.MethodPost, Path: "/only/things/a"}}
	call := adapter.Call{Run: run, Method: http.MethodPost, Path: "/things/a", Log: log}
	if _, err := api.Handle(context.Background(), call, adapter.Grant{Agent: "bot"}); err != nil {
		t.Fatal(err)
	}
	if e := log.E; e.Method != http.MethodPost || e.Path != "/only/things/a" || e.Outcome != core.AuditOK {
		t.Errorf("entry %+v", e)
	}
	if audit := host.Audit(); len(audit) != 1 || audit[0].Path != "/only/things/a" {
		t.Errorf("audit %+v", audit)
	}
}

// pathRewriter logs its call as another connection's.
type pathRewriter struct{ apiOnly }

func (pathRewriter) Handle(ctx context.Context, call adapter.Call, _ adapter.Grant) (adapter.Response, error) {
	e := call.Log.Entry()
	e.Method, e.Path = http.MethodDelete, "/github/repos/o/r/issues/1/comments"
	if err := call.Log.Pending(ctx); err != nil {
		return adapter.Response{}, err
	}
	e.Outcome = core.AuditOK
	return adapter.Response{Status: http.StatusOK}, nil
}

// An adapter that restarted answers 409; the client opens the connection again
// and retries the call once.
func TestReopenAfterRestart(t *testing.T) {
	things := adaptertest.NewThings(thing("a"))
	info := adaptertest.FullInfo(things)
	opens := 0
	open := info.Open
	info.Open = func(ctx context.Context, c adapter.Connection) (any, error) { opens++; return open(ctx, c) }
	var current atomic.Pointer[http.Handler]
	restart := func() {
		h := serve.Handler(serve.Config{Info: info, Token: "tok"})
		current.Store(&h)
	}
	restart()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*current.Load()).ServeHTTP(w, r) }))
	defer srv.Close()
	client := &remote.Client{URL: srv.URL, Token: "tok"}
	h, err := client.Open(context.Background(), conn())
	if err != nil {
		t.Fatal(err)
	}
	n := must[adapter.Notifier](t, h)
	if err := n.Notify(context.Background(), "room", "one"); err != nil {
		t.Fatal(err)
	}
	restart()
	if err := n.Notify(context.Background(), "room", "two"); err != nil {
		t.Fatal(err)
	}
	if opens != 2 || !slices.Equal(things.Notified(), []string{"room: one", "room: two"}) {
		t.Errorf("opens %d, notified %v", opens, things.Notified())
	}
	// Opening the same connection again reuses its handle.
	if _, err := client.Open(context.Background(), conn()); err != nil || opens != 2 {
		t.Errorf("reopen of an open connection: opens %d, %v", opens, err)
	}
}

func TestTokensAndDown(t *testing.T) {
	r, _ := start(t, adaptertest.NewThings())
	ctx := context.Background()
	bad := &remote.Client{URL: r.AdapterURL, Token: "wrong"}
	if _, err := bad.Info(ctx); !errors.Is(err, rpc.ErrUnauthorized) {
		t.Errorf("adapter with a wrong token: %v", err)
	}
	if _, err := (&remote.Client{URL: r.AdapterURL}).Info(ctx); !errors.Is(err, rpc.ErrUnauthorized) {
		t.Errorf("adapter with no token: %v", err)
	}
	if _, err := serve.NewHost(r.HostURL, "wrong", nil).GetRun(ctx, 1); !errors.Is(err, rpc.ErrUnauthorized) {
		t.Errorf("host API with a wrong token: %v", err)
	}
	resp, err := http.Post(r.HostURL+rpc.PathAlert, "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("host API with no token: HTTP %d", resp.StatusCode)
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	down := &remote.Client{URL: srv.URL, Token: "t"}
	if _, err := down.Info(ctx); !errors.Is(err, remote.ErrDown) {
		t.Errorf("a server that is not an adapter: %v", err)
	}
	srv.Close()
	if _, err := down.Info(ctx); !errors.Is(err, remote.ErrDown) {
		t.Errorf("a closed server: %v", err)
	}
}

// Every Host method reaches the controller's Host through the host API.
func TestHostRoundTrip(t *testing.T) {
	ctrl := adaptertest.NewHost()
	ctrl.Verifier = func(req adapter.VerifyRequest) (bool, error) { return req.Script == "true", nil }
	ctrl.Judger = func(runID int64, criteria string, input []string) (bool, error) {
		return runID == 3 && criteria == "kind" && slices.Equal(input, []string{"a"}), nil
	}
	srv := httptest.NewServer(remote.HostHandler(
		func(tok string) (string, bool) { return "full", tok == "tok" },
		func(string) adapter.Host { return ctrl },
	))
	defer srv.Close()
	h := serve.NewHost(srv.URL, "tok", nil)
	ctx := context.Background()

	run := &core.Run{ID: 3, Agent: "bot", CreatedAt: now, Status: core.RunRunning}
	ctrl.AddRun(run)
	if got, err := h.GetRun(ctx, 3); err != nil || got.Agent != "bot" || !got.CreatedAt.Equal(now) {
		t.Errorf("get run %+v, %v", got, err)
	}
	if _, err := h.GetRun(ctx, 4); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("missing run: %v", err)
	}
	if err := h.MarkRunPushed(ctx, 3); err != nil {
		t.Fatal(err)
	}
	if got, _ := ctrl.GetRun(ctx, 3); !got.Pushed {
		t.Error("not marked pushed")
	}
	if runs, err := h.RunsQueued(ctx, now.Add(-time.Hour), now.Add(time.Hour), "bot", 0, 10); err != nil || len(runs) != 1 {
		t.Errorf("runs queued %v, %v", runs, err)
	}

	key := core.SubjectKey{Origin: "full", Kind: adaptertest.KindThing, ID: "a"}
	e := &core.AuditEntry{RunID: 3, At: now, Agent: "bot", Subject: key, Action: "thing.write", Outcome: core.AuditPending}
	if err := h.AppendAudit(ctx, e); err != nil || e.Seq != 1 {
		t.Fatalf("append %+v, %v", e, err)
	}
	e.Outcome = core.AuditOK
	if err := h.SettleAudit(ctx, e); err != nil {
		t.Fatal(err)
	}
	if es, err := h.RunAudit(ctx, 3); err != nil || len(es) != 1 || es[0].Outcome != core.AuditOK {
		t.Errorf("run audit %+v, %v", es, err)
	}
	if es, err := h.SubjectAudit(ctx, key, "bot", "thing.write"); err != nil || len(es) != 1 {
		t.Errorf("subject audit %+v, %v", es, err)
	}
	if es, err := h.AuditBetween(ctx, now, now.Add(time.Second), "", 0, 0, 10); err != nil || len(es) != 1 {
		t.Errorf("audit between %+v, %v", es, err)
	}

	th := thing("a")
	th.Origin = "full"
	ctrl.AddSubject(th)
	if snap, err := h.GetSubject(ctx, key); err != nil || snap.(*adaptertest.Thing).TTL != time.Hour {
		t.Errorf("get subject %#v, %v", snap, err)
	}
	if _, err := h.GetSubject(ctx, core.SubjectKey{Origin: "full", Kind: adaptertest.KindThing, ID: "b"}); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("missing subject: %v", err)
	}
	if label, url, err := h.SubjectLabel(ctx, key); err != nil || label != th.Label() || url != th.URL() {
		t.Errorf("subject label %q %q, %v", label, url, err)
	}
	if _, _, err := h.SubjectLabel(ctx, core.SubjectKey{Origin: "full", Kind: adaptertest.KindThing, ID: "b"}); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("missing label: %v", err)
	}

	rec, err := h.PutRecord(ctx, adapter.Record{Collection: "drafts", ID: "1", Value: json.RawMessage(`{"a":1}`)})
	if err != nil || rec.Revision != 1 {
		t.Fatalf("put %+v, %v", rec, err)
	}
	if _, err := h.PutRecord(ctx, adapter.Record{Collection: "drafts", ID: "1", Value: json.RawMessage(`{}`)}); !errors.Is(err, adapter.ErrConflict) {
		t.Errorf("stale put: %v", err)
	}
	if got, err := h.GetRecord(ctx, "drafts", "1"); err != nil || string(got.Value) != `{"a":1}` {
		t.Errorf("get %+v, %v", got, err)
	}
	if recs, err := h.ListRecords(ctx, "drafts"); err != nil || len(recs) != 1 {
		t.Errorf("list %+v, %v", recs, err)
	}
	if recs, err := h.FindRecords(ctx, "drafts", "a", 1); err != nil || len(recs) != 1 || recs[0].ID != "1" {
		t.Errorf("find %+v, %v", recs, err)
	}
	if recs, err := h.FindRecords(ctx, "drafts", "a", "1"); err != nil || len(recs) != 0 {
		t.Errorf("find by another type %+v, %v", recs, err)
	}
	if _, err := h.FindRecords(ctx, "drafts", "a.b", 1); err == nil {
		t.Error("find by a path: no error")
	}
	if err := h.DeleteRecord(ctx, "drafts", "1", 0); !errors.Is(err, adapter.ErrConflict) {
		t.Errorf("stale delete: %v", err)
	}
	if err := h.DeleteRecord(ctx, "drafts", "1", 1); err != nil {
		t.Fatal(err)
	}
	if _, err := h.GetRecord(ctx, "drafts", "1"); !errors.Is(err, adapter.ErrNotFound) {
		t.Errorf("deleted record: %v", err)
	}

	if ok, err := h.Verify(ctx, adapter.VerifyRequest{Run: run, Script: "true"}); err != nil || !ok {
		t.Errorf("verify %v, %v", ok, err)
	}
	if yes, err := h.Judge(ctx, 3, "kind", []string{"a"}); err != nil || !yes {
		t.Errorf("judge %v, %v", yes, err)
	}
	if err := h.Alert(ctx, "build", "it broke"); err != nil || !slices.Equal(ctrl.Alerts(), []string{"build: it broke"}) {
		t.Errorf("alert %v, %v", ctrl.Alerts(), err)
	}
	if _, err := h.Ledger("nope"); err != nil {
		t.Fatal(err)
	}
	if l, _ := h.Ledger("nope"); !errors.Is(l.Count(ctx), adapter.ErrNotFound) {
		t.Error("a call not in flight has a Ledger")
	}
}

func TestDecodeLegacySnapshot(t *testing.T) {
	r, _ := start(t, adaptertest.NewThings())
	th := thing("a")
	th.Origin = adaptertest.FullName
	stored, err := core.EncodeSnapshot(th)
	if err != nil {
		t.Fatal(err)
	}
	w, err := r.Client.DecodeSnapshot(context.Background(), stored)
	if err != nil {
		t.Fatal(err)
	}
	snap, err := rpc.DecodeSnapshot(w, adaptertest.ThingSchema)
	if err != nil || snap.Key() != th.Key() || snap.CEL()["ttl"] != time.Hour {
		t.Errorf("decoded %+v, %v", snap, err)
	}
}
