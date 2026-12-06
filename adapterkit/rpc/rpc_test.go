package rpc_test

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
)

func thing() *adaptertest.Thing {
	return &adaptertest.Thing{
		Origin: "full", ID: "a", Rev: 3, At: time.Date(2026, 5, 1, 12, 30, 0, 123456789, time.UTC),
		TTL: 90 * time.Minute, Tags: []string{"x", "y"}, Counts: map[string]int{"up": 2}, Owner: "jo",
		Steps: []adaptertest.Step{{Name: "build", Took: 2500 * time.Millisecond}},
		Extra: map[string]any{"n": 7, "list": []any{"a", true}},
	}
}

// The controller's CEL of a snapshot read off the wire is what the adapter's
// own snapshot gives, type for type.
func TestSnapshotCELRoundTrip(t *testing.T) {
	th := thing()
	w, err := rpc.Encode(th)
	if err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(w)
	if err != nil {
		t.Fatal(err)
	}
	var back rpc.Wire
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	snap, err := rpc.DecodeSnapshot(back, adaptertest.ThingSchema)
	if err != nil {
		t.Fatal(err)
	}
	want := th.CEL()
	// dyn is read as rpc.DecodeJSON reads JSON: whole numbers as int64.
	want["extra"] = map[string]any{"n": int64(7), "list": []any{"a", true}}
	if got := snap.CEL(); !reflect.DeepEqual(got, want) {
		t.Errorf("CEL is\n%#v\nwant\n%#v", got, want)
	}
	if snap.Key() != th.Key() || snap.Type() != th.Type() || snap.Version() != "3" || !snap.ActivityAt().Equal(th.At) ||
		!snap.Open() || snap.Label() != th.Label() || snap.URL() != th.URL() || snap.Scope() != "all" || snap.Author() != "jo" {
		t.Errorf("generic fields differ: %+v", snap.Wire())
	}
	// A caller may change what CEL returns.
	snap.CEL()["tags"].([]any)[0] = "changed"
	if snap.CEL()["tags"].([]any)[0] != "x" {
		t.Error("CEL shares its map between calls")
	}
	// Its JSON is the wire form, and Encode passes it through unchanged.
	if again, _ := rpc.Encode(snap); !reflect.DeepEqual(again, back) {
		t.Error("Encode of a wire snapshot changed it")
	}
	// The adapter reads it back as its own type.
	local, err := rpc.Local(back)
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := local.(*adaptertest.Thing); !ok || got.TTL != th.TTL || got.Steps[0] != th.Steps[0] {
		t.Errorf("Local is %#v", local)
	}
}

func TestDecodeSnapshotRefusesWrongTypes(t *testing.T) {
	for name, cel := range map[string]string{
		"string":    `{"id": 1}`,
		"int":       `{"rev": 1.5}`,
		"timestamp": `{"at": "yesterday"}`,
		"duration":  `{"ttl": 5}`,
		"nested":    `{"steps": [{"took": "1x"}]}`,
		"map":       `{"counts": {"up": "two"}}`,
	} {
		w := rpc.Wire{Key: adaptertest.Key(adaptertest.KindItem, "a"), CEL: json.RawMessage(cel)}
		if _, err := rpc.DecodeSnapshot(w, adaptertest.ThingSchema); err == nil {
			t.Errorf("%s: decoded %s", name, cel)
		}
	}
}

func TestLocalUnknownTypeIsGeneric(t *testing.T) {
	w := rpc.Wire{Key: core.SubjectKey{Origin: "other", Kind: "pr", ID: "1"}, Type: "other.pr", Label: "pr 1", CEL: json.RawMessage(`{"number": 1}`)}
	snap, err := rpc.Local(w)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Label() != "pr 1" || snap.CEL()["number"] != int64(1) {
		t.Errorf("Local is %+v", snap)
	}
}

// Errors keep their alert kinds, the parts of a join, and the sentinels.
func TestErrorRoundTrip(t *testing.T) {
	err := errors.Join(&adapter.Alert{Kind: "github_auth", Err: errors.New("forbidden")}, errors.New("plain"))
	var e rpc.Error
	if err := json.Unmarshal([]byte(mustJSON(t, rpc.ErrorOf(err))), &e); err != nil {
		t.Fatal(err)
	}
	back := e.Err()
	parts := back.(interface{ Unwrap() []error }).Unwrap()
	var a, plain *adapter.Alert
	if len(parts) != 2 || !errors.As(parts[0], &a) || a.Kind != "github_auth" || errors.As(parts[1], &plain) || parts[1].Error() != "plain" {
		t.Errorf("rebuilt %#v", parts)
	}
	if back.Error() != err.Error() {
		t.Errorf("message %q, want %q", back.Error(), err.Error())
	}
	nf := rpc.ErrorOf(errors.Join(errors.New("x"))).Err()
	if errors.Is(nf, adapter.ErrNotFound) {
		t.Error("a plain error became not found")
	}
	if got := rpc.ErrorOf(&adapter.Alert{Kind: "k", Err: adapter.ErrNotFound}).Err(); !errors.Is(got, adapter.ErrNotFound) || !strings.Contains(got.Error(), "not found") {
		t.Errorf("sentinel lost: %v", got)
	}
	if rpc.ErrorOf(nil) != nil || (*rpc.Error)(nil).Err() != nil {
		t.Error("nil is not nil")
	}
}

func TestInfoValidate(t *testing.T) {
	good := rpc.InfoOf(adaptertest.FullInfo(adaptertest.NewThings()))
	if err := good.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*rpc.Info){
		"version":    func(i *rpc.Info) { i.InterfaceVersion++ },
		"name":       func(i *rpc.Info) { i.Name = "Bad Name" },
		"capability": func(i *rpc.Info) { i.Capabilities = append(i.Capabilities, "viewer") },
		"no kinds":   func(i *rpc.Info) { i.Kinds = nil },
		"list": func(i *rpc.Info) {
			i.Kinds = []adapter.KindSchema{{Kind: "x", Fields: map[string]adapter.Type{"l": {Kind: adapter.KindList}}}}
		},
		"type": func(i *rpc.Info) {
			i.Kinds = []adapter.KindSchema{{Kind: "x", Fields: map[string]adapter.Type{"f": {Kind: "float"}}}}
		},
		"end action": func(i *rpc.Info) { i.EndActions = map[string]adapter.EndAction{"full.x": {Kind: "nope", Grant: "g"}} },
	} {
		info := good
		info.Kinds = append([]adapter.KindSchema(nil), good.Kinds...)
		change(&info)
		if info.Validate() == nil {
			t.Errorf("%s: valid", name)
		}
	}
}

// facts is FullInfo with every fact an adapter may report beyond its kinds.
func facts() adapter.Info {
	info := adaptertest.FullInfo(adaptertest.NewThings())
	info.Tools = []adapter.Tool{{Name: "thing-get", Package: "./cmd/thing-get", Allow: []string{"Bash(thing-get *)", "Bash(thing-get)"},
		RunFiles: []string{"thing.out"}, When: adapter.ToolWhen{Checkout: []core.Checkout{core.CheckoutRead}, Subject: true}}}
	info.Reactions = []string{"+1", "eyes"}
	info.Shorthand = &adapter.Shorthand{Option: "thing", Kind: adaptertest.KindThing, FirstSight: true, NoTriggers: true}
	info.HostReads = []string{adapter.HostReadStore}
	info.Pod = adapter.Pod{Memory: adapter.Resource{Request: "1Gi", Limit: "2Gi"}, ReadRuns: true,
		Env: []adapter.PodEnv{{Name: "THING_TOKEN", Secret: "things", Key: "token", Optional: true, Connection: "full"}}}
	info.SecretEnv = []string{"THING_PASSWORD"}
	info.ScopeLabel = "Shelves"
	return info
}

// Every fact crosses the wire and comes back as the adapter reported it.
func TestInfoFactsRoundTrip(t *testing.T) {
	info := facts()
	ri := rpc.InfoOf(info)
	if err := ri.Validate(); err != nil {
		t.Fatal(err)
	}
	var back rpc.Info
	if err := json.Unmarshal([]byte(mustJSON(t, ri)), &back); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(back, ri) || !back.ChecksAlertTo {
		t.Errorf("decoded\n%#v\nwant\n%#v", back, ri)
	}
	a := back.Adapter()
	if !reflect.DeepEqual(a.Tools, info.Tools) || !reflect.DeepEqual(a.Reactions, info.Reactions) || *a.Shorthand != *info.Shorthand ||
		!reflect.DeepEqual(a.HostReads, info.HostReads) || !reflect.DeepEqual(a.Pod, info.Pod) ||
		!reflect.DeepEqual(a.SecretEnv, info.SecretEnv) || a.ScopeLabel != info.ScopeLabel {
		t.Errorf("Adapter is %#v", a)
	}
	// An adapter that reports none of them sends none of their keys.
	plain := mustJSON(t, rpc.InfoOf(adapter.Info{Name: "plain", Capabilities: []adapter.Capability{adapter.CapAPI}}))
	for _, k := range []string{"tools", "reactions", "shorthand", "host_reads", "pod", "secret_env", "scope_label", "checks_alert_to"} {
		if strings.Contains(plain, `"`+k+`"`) {
			t.Errorf("%s is on the wire: %s", k, plain)
		}
	}
}

func TestInfoFactsValidate(t *testing.T) {
	for name, change := range map[string]func(*adapter.Info){
		"tool name":      func(i *adapter.Info) { i.Tools[0].Name = "Thing" },
		"tool twice":     func(i *adapter.Info) { i.Tools = append(i.Tools, i.Tools[0]) },
		"engine tool":    func(i *adapter.Info) { i.Tools[0].Name = "jingles-save" },
		"denied tool":    func(i *adapter.Info) { i.Tools[0].Name = "curl" },
		"package":        func(i *adapter.Info) { i.Tools[0].Package = "cmd/thing-get" },
		"package up":     func(i *adapter.Info) { i.Tools[0].Package = "./../other" },
		"package dirty":  func(i *adapter.Info) { i.Tools[0].Package = "./cmd//thing-get" },
		"allow other":    func(i *adapter.Info) { i.Tools[0].Allow = []string{"Bash(gh *)"} },
		"allow prefix":   func(i *adapter.Info) { i.Tools[0].Allow = []string{"Bash(thing-getter *)"} },
		"allow unclosed": func(i *adapter.Info) { i.Tools[0].Allow = []string{"Bash(thing-get *"} },
		"checkout":       func(i *adapter.Info) { i.Tools[0].When.Checkout = []core.Checkout{"full"} },
		"run file path":  func(i *adapter.Info) { i.Tools[0].RunFiles = []string{"../thing.out"} },
		"run file empty": func(i *adapter.Info) { i.Tools[0].RunFiles = []string{""} },
		"reaction":       func(i *adapter.Info) { i.Reactions = []string{"eyes", "eyes"} },
		"shorthand":      func(i *adapter.Info) { i.Shorthand.Kind = "nope" },
		"host read":      func(i *adapter.Info) { i.HostReads = []string{"secrets"} },
		"resource":       func(i *adapter.Info) { i.Pod.CPU = adapter.Resource{Request: "1"} },
		"pod env name":   func(i *adapter.Info) { i.Pod.Env[0].Name = "thing-token" },
		"pod env key":    func(i *adapter.Info) { i.Pod.Env[0].Key = "" },
		"secret env":     func(i *adapter.Info) { i.SecretEnv = []string{"lower"} },
	} {
		info := facts()
		change(&info)
		if rpc.InfoOf(info).Validate() == nil {
			t.Errorf("%s: valid", name)
		}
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

// A Connection crosses the wire without its secrets, its Values with their
// types.
func TestConnectionRoundTrip(t *testing.T) {
	at := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	c := adapter.Connection{
		Name: "github", Owner: "jo", Scope: []string{"o/r"}, Settings: map[string]any{"posting": map[string]any{"default": "manual"}},
		Values: map[string]any{
			"stale": 36 * time.Hour, "max": int64(3), "ratio": 0.5, "at": at, "list": []any{"a", time.Second},
			"odd": map[string]any{"$duration": "not a tag", "n": int64(1)}, "none": nil,
		},
		Secrets: map[string][]byte{"write": []byte("token")},
		Grants:  map[string]adapter.Grant{"bot": {Agent: "bot", Scope: []string{"o/r"}}},
		Actions: map[string]json.RawMessage{"pr.read": json.RawMessage(`{"rest":[{"method":"GET"}]}`)},
		DataDir: "/data/adapters/github", RunsDir: "/data/runs",
	}
	b, err := rpc.EncodeConnection(c)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "token") {
		t.Errorf("a secret went on the wire: %s", b)
	}
	got, err := rpc.DecodeConnection(b)
	if err != nil {
		t.Fatal(err)
	}
	want := c
	want.Secrets = nil
	if !reflect.DeepEqual(got, want) {
		t.Errorf("decoded\n%#v\nwant\n%#v", got, want)
	}
}

func TestDecodeJSON(t *testing.T) {
	v, err := rpc.DecodeJSON([]byte(`{"id": 12345678901, "ratio": 0.5, "nodes": [{"n": 1}], "x": null}`))
	if err != nil {
		t.Fatal(err)
	}
	m := v.(map[string]any)
	if m["id"] != int64(12345678901) || m["ratio"] != 0.5 || m["nodes"].([]any)[0].(map[string]any)["n"] != int64(1) || m["x"] != nil {
		t.Errorf("DecodeJSON = %#v", m)
	}
	if _, err := rpc.DecodeJSON([]byte(`{`)); err == nil {
		t.Error("bad JSON accepted")
	}
}
