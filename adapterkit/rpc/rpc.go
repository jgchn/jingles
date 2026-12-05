// Package rpc is the wire between the controller and an adapter running as its
// own process: HTTP+JSON under /v1/, both ways authenticated by the
// connection's bearer token. The adapter serves the capability endpoints
// (package serve); the controller serves the host API, /v1/host/... (package
// remote). Both ends build on the types here, so they never drift apart.
//
// Every request is a POST of a JSON body, except GET /v1/info. Plain-data types
// of packages adapter and core travel as encoding/json writes them; the
// messages here name their fields in snake_case.
package rpc

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// InterfaceVersion is the version of this wire and of the capability
// interfaces. Bump it on any change an adapter built against the old one would
// get wrong; the controller refuses an adapter that reports another.
const InterfaceVersion = 1

// The adapter's endpoints.
const (
	PathInfo        = "/v1/info"
	PathCheck       = "/v1/check"
	PathOptions     = "/v1/options"
	PathOpen        = "/v1/open"
	PathPoll        = "/v1/source/poll"
	PathView        = "/v1/source/view"
	PathLastActed   = "/v1/source/last_acted"
	PathAcknowledge = "/v1/source/acknowledge"
	PathRunVars     = "/v1/source/run_vars"
	PathEndDo       = "/v1/end/do"
	PathNotify      = "/v1/notify"
	PathHandle      = "/v1/api/handle"
	PathSettle      = "/v1/api/settle"
	PathPrepare     = "/v1/workspace/prepare"
	PathCleanup     = "/v1/workspace/cleanup"
	PathTick        = "/v1/upkeep/tick"
	PathReconcile   = "/v1/upkeep/reconcile"
	PathDecode      = "/v1/snapshots/decode"
)

// The controller's host API, one endpoint per adapter.Host method.
const (
	PathLedgerCount   = "/v1/host/ledger/count"
	PathLedgerPending = "/v1/host/ledger/pending"
	PathLedgerUpdate  = "/v1/host/ledger/update"
	PathLedgerSettle  = "/v1/host/ledger/settle"
	PathVerify        = "/v1/host/verify"
	PathJudge         = "/v1/host/judge"
	PathGetRun        = "/v1/host/runs/get"
	PathMarkRunPushed = "/v1/host/runs/mark_pushed"
	PathRunsQueued    = "/v1/host/runs/queued"
	PathRunAudit      = "/v1/host/audit/run"
	PathSubjectAudit  = "/v1/host/audit/subject"
	PathAppendAudit   = "/v1/host/audit/append"
	PathSettleAudit   = "/v1/host/audit/settle"
	PathAuditBetween  = "/v1/host/audit/between"
	PathGetSubject    = "/v1/host/subjects/get"
	PathSubjectLabel  = "/v1/host/subjects/label"
	PathGetRecord     = "/v1/host/records/get"
	PathPutRecord     = "/v1/host/records/put"
	PathDeleteRecord  = "/v1/host/records/delete"
	PathListRecords   = "/v1/host/records/list"
	PathFindRecords   = "/v1/host/records/find"
	PathAlert         = "/v1/host/alert"
)

// HeaderOpen carries the open connection's hash on every call after /v1/open.
const HeaderOpen = "Jingles-Open"

// The optional capabilities an open handle may have beyond Info.Capabilities,
// as /v1/open reports them.
const (
	CapViewer       adapter.Capability = "viewer"
	CapBaseliner    adapter.Capability = "baseliner"
	CapAcknowledger adapter.Capability = "acknowledger"
	CapRunVars      adapter.Capability = "run_vars"
	CapEndActor     adapter.Capability = "end_actor"
	CapNotifier     adapter.Capability = "notifier"
)

// Capabilities lists every capability /v1/open may report, primary ones
// first: the bit order of a handle's capability set.
var Capabilities = []adapter.Capability{
	adapter.CapSource, CapViewer, CapBaseliner, CapAcknowledger, CapRunVars, CapEndActor,
	CapNotifier, adapter.CapAPI, adapter.CapWorkspace, adapter.CapUpkeep,
}

// HandleCapabilities is what h implements of Capabilities; a primary one counts
// only when info lists it.
func HandleCapabilities(info adapter.Info, h any) []adapter.Capability {
	var out []adapter.Capability
	add := func(c adapter.Capability, ok bool) {
		primary := c == adapter.CapSource || c == adapter.CapAPI || c == adapter.CapWorkspace || c == adapter.CapUpkeep
		if ok && (!primary || slices.Contains(info.Capabilities, c)) {
			out = append(out, c)
		}
	}
	_, src := h.(adapter.Source)
	add(adapter.CapSource, src)
	_, ok := h.(adapter.Viewer)
	add(CapViewer, ok)
	_, ok = h.(adapter.Baseliner)
	add(CapBaseliner, ok)
	_, ok = h.(adapter.Acknowledger)
	add(CapAcknowledger, ok)
	_, ok = h.(adapter.RunVars)
	add(CapRunVars, ok)
	_, ok = h.(adapter.EndActor)
	add(CapEndActor, ok)
	_, ok = h.(adapter.Notifier)
	add(CapNotifier, ok)
	_, ok = h.(adapter.API)
	add(adapter.CapAPI, ok)
	_, ok = h.(adapter.Workspace)
	add(adapter.CapWorkspace, ok)
	_, ok = h.(adapter.Upkeep)
	add(adapter.CapUpkeep, ok)
	return out
}

// Info is GET /v1/info: adapter.Info without its funcs, and the interface
// version the adapter was built against.
type Info struct {
	Name             string                       `json:"name"`
	InterfaceVersion int                          `json:"interface_version"`
	Capabilities     []adapter.Capability         `json:"capabilities"`
	Kinds            []adapter.KindSchema         `json:"kinds,omitempty"`
	EndActions       map[string]adapter.EndAction `json:"end_actions,omitempty"`
	Builtin          bool                         `json:"builtin,omitempty"`
	// ChecksSettings and ChecksActions say the adapter has Info.Settings and
	// Info.Actions, which /v1/check runs; ChecksOptions that it has
	// Info.Options, which /v1/options runs.
	ChecksSettings bool `json:"checks_settings,omitempty"`
	ChecksActions  bool `json:"checks_actions,omitempty"`
	ChecksOptions  bool `json:"checks_options,omitempty"`
}

// InfoOf is info as /v1/info reports it.
func InfoOf(info adapter.Info) Info {
	return Info{
		Name: info.Name, InterfaceVersion: InterfaceVersion, Capabilities: info.Capabilities,
		Kinds: info.Kinds, EndActions: info.EndActions, Builtin: info.Builtin,
		ChecksSettings: info.Settings != nil, ChecksActions: info.Actions != nil, ChecksOptions: info.Options != nil,
	}
}

// Adapter is the plain data of i as an adapter.Info, with no funcs.
func (i Info) Adapter() adapter.Info {
	return adapter.Info{Name: i.Name, Capabilities: i.Capabilities, Kinds: i.Kinds, EndActions: i.EndActions, Builtin: i.Builtin}
}

// Kind is the schema of kind.
func (i Info) Kind(kind core.SubjectKind) (adapter.KindSchema, bool) {
	a := i.Adapter()
	return a.Kind(kind)
}

// Validate checks what adapter.Register checks, the interface version, and that
// every schema is well formed, so a bad Info is refused before it is used.
func (i Info) Validate() error {
	if i.InterfaceVersion != InterfaceVersion {
		return fmt.Errorf("adapter %s: interface version %d, want %d", i.Name, i.InterfaceVersion, InterfaceVersion)
	}
	if !core.ValidOrigin(i.Name) {
		return fmt.Errorf("adapter: bad name %q", i.Name)
	}
	for _, c := range i.Capabilities {
		if c != adapter.CapSource && c != adapter.CapAPI && c != adapter.CapWorkspace && c != adapter.CapUpkeep {
			return fmt.Errorf("adapter %s: unknown capability %q", i.Name, c)
		}
	}
	if slices.Contains(i.Capabilities, adapter.CapSource) != (len(i.Kinds) > 0) {
		return fmt.Errorf("adapter %s: a source must publish kinds, and only a source", i.Name)
	}
	seen := map[core.SubjectKind]bool{}
	for _, k := range i.Kinds {
		if k.Kind == "" || seen[k.Kind] {
			return fmt.Errorf("adapter %s: kind %q is empty or listed twice", i.Name, k.Kind)
		}
		seen[k.Kind] = true
		if err := ValidType(k.Type()); err != nil {
			return fmt.Errorf("adapter %s, kind %s: %w", i.Name, k.Kind, err)
		}
	}
	for name, e := range i.EndActions {
		if !seen[e.Kind] || e.Grant == "" {
			return fmt.Errorf("adapter %s, end action %s: needs a grant and one of the source's kinds", i.Name, name)
		}
	}
	return nil
}

// ValidType reports the first malformed part of t: an unknown kind, a list or
// map without its element, or an object without fields.
func ValidType(t adapter.Type) error {
	switch t.Kind {
	case adapter.KindString, adapter.KindBool, adapter.KindInt, adapter.KindTimestamp, adapter.KindDuration, adapter.KindDyn:
		return nil
	case adapter.KindList, adapter.KindMap:
		if t.Elem == nil {
			return fmt.Errorf("a %s without its element type", t.Kind)
		}
		return ValidType(*t.Elem)
	case adapter.KindObject:
		if len(t.Fields) == 0 {
			return fmt.Errorf("an object without fields")
		}
		for _, name := range t.FieldNames() {
			if err := ValidType(t.Fields[name]); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
		}
		return nil
	}
	return fmt.Errorf("unknown type %q", t.Kind)
}

// CheckRequest is POST /v1/check: a connection's settings as config.yaml has
// them, for Info.Settings, and its Definitions, for Info.Actions.
type CheckRequest struct {
	Settings map[string]any             `json:"settings,omitempty"`
	Actions  map[string]json.RawMessage `json:"actions,omitempty"`
	Scopes   map[string]json.RawMessage `json:"scopes,omitempty"`
	Secrets  []string                   `json:"secrets,omitempty"`
	Values   Values                     `json:"values,omitempty"`
	Images   []string                   `json:"images,omitempty"`
}

// CheckRequestOf is the check of settings and d.
func CheckRequestOf(settings map[string]any, d adapter.Definitions) CheckRequest {
	return CheckRequest{Settings: settings, Actions: d.Actions, Scopes: d.Scopes, Secrets: d.Secrets, Values: d.Values, Images: d.Images}
}

// Definitions are the request's Definitions.
func (r CheckRequest) Definitions() adapter.Definitions {
	return adapter.Definitions{Actions: r.Actions, Scopes: r.Scopes, Secrets: r.Secrets, Values: r.Values, Images: r.Images}
}

// CheckResponse is the settings with defaults filled in (as written when the
// adapter does not check them) and, when the adapter's connections have
// actions, their Vocabulary. A failed check is the error shape, every problem
// of the settings and of the definitions one part of a joined error.
type CheckResponse struct {
	Settings   map[string]any      `json:"settings"`
	Vocabulary *adapter.Vocabulary `json:"vocabulary,omitempty"`
}

// OptionsRequest is POST /v1/options: an agent file's source options, for
// Info.Options.
type OptionsRequest struct {
	Kind    core.SubjectKind `json:"kind"`
	Every   time.Duration    `json:"every"` // in nanoseconds
	Options map[string]any   `json:"options"`
}

// OptionsResponse is the options resolved; a failed check is the error shape,
// each problem one part of a joined error.
type OptionsResponse struct {
	Options map[string]any `json:"options"`
}

// OpenResponse answers POST /v1/open, whose body is EncodeConnection's: Hash names the open connection in HeaderOpen, and Capabilities are what
// its handle implements (HandleCapabilities).
type OpenResponse struct {
	Hash         string               `json:"hash"`
	Capabilities []adapter.Capability `json:"capabilities"`
}

// Watch is adapter.Watch as data. Unfinished lists the subjects of Last and
// Refresh with an unfinished run, which the client works out with
// Watch.Unfinished; Listed says the caller wants PollResponse.Listed.
type Watch struct {
	Kind         core.SubjectKind         `json:"kind"`
	ClosedWithin time.Duration            `json:"closed_within,omitempty"`
	Agents       map[string]adapter.Grant `json:"agents,omitempty"`
	Refresh      []core.SubjectKey        `json:"refresh,omitempty"`
	Last         []Wire                   `json:"last,omitempty"`
	Listed       bool                     `json:"listed,omitempty"`
	Options      map[string]any           `json:"options,omitempty"`
	Now          time.Time                `json:"now"`
	Unfinished   []core.SubjectKey        `json:"unfinished,omitempty"`
}

// PollResponse is Poll's changes, the scopes it listed in order, and its
// error, which leaves the changes good.
type PollResponse struct {
	Changes []Change `json:"changes"`
	Listed  []Listed `json:"listed,omitempty"`
	Error   *Error   `json:"error,omitempty"`
}

// Change is adapter.Change without Old, which is always the Watch's Last
// snapshot of Key, so the client fills it in.
type Change struct {
	Key    core.SubjectKey `json:"key"`
	New    Wire            `json:"new"`
	Agents []string        `json:"agents"`
}

// Listed is one call of Watch.Listed.
type Listed struct {
	Scope  string   `json:"scope"`
	Agents []string `json:"agents"`
}

// ViewRequest is Viewer.View's arguments.
type ViewRequest struct {
	Snapshot Wire           `json:"snapshot"`
	Options  map[string]any `json:"options,omitempty"`
}

// SnapshotResponse carries one snapshot back.
type SnapshotResponse struct {
	Snapshot Wire `json:"snapshot"`
}

// LastActedRequest is Baseliner.LastActed's arguments.
type LastActedRequest struct {
	Agent string          `json:"agent"`
	Key   core.SubjectKey `json:"key"`
}

// LastActedResponse is the version LastActed found, "" for none.
type LastActedResponse struct {
	Version string `json:"version"`
}

// AcknowledgeRequest is Acknowledger.Acknowledge's arguments; Match is the
// regexp's source.
type AcknowledgeRequest struct {
	Snapshot Wire      `json:"snapshot"`
	Since    time.Time `json:"since"`
	Match    string    `json:"match"`
	Reaction string    `json:"reaction"`
}

// Regexp compiles Match.
func (r AcknowledgeRequest) Regexp() (*regexp.Regexp, error) { return regexp.Compile(r.Match) }

// AcknowledgeResponse is the newest acknowledged message's time, and the error
// for what was not acknowledged.
type AcknowledgeResponse struct {
	Acked time.Time `json:"acked"`
	Error *Error    `json:"error,omitempty"`
}

// RunVarsRequest is RunVars.RunVars's argument.
type RunVarsRequest struct {
	Snapshot Wire `json:"snapshot"`
}

// RunVarsResponse is the run's prompt values.
type RunVarsResponse struct {
	Vars map[string]string `json:"vars,omitempty"`
}

// DoRequest is EndActor.Do's arguments.
type DoRequest struct {
	Action   string      `json:"action"`
	Run      adapter.Run `json:"run"`
	Snapshot Wire        `json:"snapshot"`
}

// NotifyRequest is Notifier.Notify's arguments.
type NotifyRequest struct {
	To   string `json:"to"`
	Text string `json:"text"`
}

// HandleRequest is API.Handle's arguments. CallID names the call's Ledger,
// which the controller holds; the adapter reaches it through the host API.
type HandleRequest struct {
	CallID string        `json:"call_id"`
	Call   Call          `json:"call"`
	Grant  adapter.Grant `json:"grant"`
}

// Call is adapter.Call as data, with its Ledger's entry as the core set it.
// Body is base64 in JSON, as encoding/json writes []byte.
type Call struct {
	Run      *core.Run       `json:"run"`
	Method   string          `json:"method"`
	Path     string          `json:"path"`
	RawPath  string          `json:"raw_path,omitempty"`
	RawQuery string          `json:"raw_query,omitempty"`
	Header   http.Header     `json:"header,omitempty"`
	Body     []byte          `json:"body,omitempty"`
	Entry    core.AuditEntry `json:"entry"`
}

// HandleResponse is Handle's response and the call's entry as the adapter left
// it, which the core writes. Error, when set, means the outcome is unknown.
type HandleResponse struct {
	Response adapter.Response `json:"response"`
	Entry    core.AuditEntry  `json:"entry"`
	Error    *Error           `json:"error,omitempty"`
}

// SettleRequest is API.Settle's entries.
type SettleRequest struct {
	Entries []core.AuditEntry `json:"entries"`
}

// SettleResponse is the same entries as Settle left them, even with its error.
type SettleResponse struct {
	Entries []core.AuditEntry `json:"entries"`
	Error   *Error            `json:"error,omitempty"`
}

// RunRequest is a Workspace call's run.
type RunRequest struct {
	Run adapter.Run `json:"run"`
}

// PrepareResponse is what Prepare adds to the run's pod.
type PrepareResponse struct {
	Patch adapter.PodPatch `json:"patch"`
}

// DecodeRequest is a snapshot as the store kept it before the wire form
// (core.EncodeSnapshot), for the adapter whose type it is to read once.
type DecodeRequest struct {
	Stored string `json:"stored"`
}

// Empty is a request or response with nothing in it.
type Empty struct{}

// LedgerRequest is a call of the Ledger of call CallID: Entry is the call's
// entry as the adapter has it, or for settle the earlier entry it settled.
type LedgerRequest struct {
	CallID string          `json:"call_id"`
	Entry  core.AuditEntry `json:"entry"`
}

// EntryResponse is an entry as the controller left it (Pending and
// AppendAudit give it its Seq).
type EntryResponse struct {
	Entry core.AuditEntry `json:"entry"`
}

// VerifyResponse is the verify script's answer.
type VerifyResponse struct {
	OK bool `json:"ok"`
}

// JudgeRequest is Host.Judge's arguments.
type JudgeRequest struct {
	RunID    int64    `json:"run_id"`
	Criteria string   `json:"criteria"`
	Input    []string `json:"input"`
}

// JudgeResponse is the judge's answer.
type JudgeResponse struct {
	Yes bool `json:"yes"`
}

// IDRequest names a run.
type IDRequest struct {
	ID int64 `json:"id"`
}

// RunResponse is one run.
type RunResponse struct {
	Run *core.Run `json:"run"`
}

// AuditRequest is RunAudit's run or SubjectAudit's subject, agent, and action.
type AuditRequest struct {
	RunID  int64           `json:"run_id,omitempty"`
	Key    core.SubjectKey `json:"key,omitzero"`
	Agent  string          `json:"agent,omitempty"`
	Action string          `json:"action,omitempty"`
}

// AuditResponse is a list of audit entries.
type AuditResponse struct {
	Entries []*core.AuditEntry `json:"entries"`
}

// EntryRequest is the entry AppendAudit or SettleAudit writes.
type EntryRequest struct {
	Entry core.AuditEntry `json:"entry"`
}

// SubjectRequest names a subject.
type SubjectRequest struct {
	Key core.SubjectKey `json:"key"`
}

// LabelResponse is a subject's label and URL.
type LabelResponse struct {
	Label string `json:"label"`
	URL   string `json:"url,omitempty"`
}

// RecordRequest names a record, or with no ID a collection to list, or to find
// in by Field and Value (JSON).
type RecordRequest struct {
	Collection string          `json:"collection"`
	ID         string          `json:"id,omitempty"`
	Revision   int64           `json:"revision,omitempty"`
	Field      string          `json:"field,omitempty"`
	Value      json.RawMessage `json:"value,omitempty"`
}

// RecordResponse is one record.
type RecordResponse struct {
	Record adapter.Record `json:"record"`
}

// RecordsResponse is a collection's records.
type RecordsResponse struct {
	Records []adapter.Record `json:"records"`
}

// AlertRequest is Host.Alert's arguments.
type AlertRequest struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// WindowRequest is a StoreReader window: RunsQueued reads After, AuditBetween
// After (a run id) and AfterSeq.
type WindowRequest struct {
	Since    time.Time `json:"since"`
	Until    time.Time `json:"until"`
	Agent    string    `json:"agent,omitempty"`
	After    int64     `json:"after,omitempty"`
	AfterSeq int       `json:"after_seq,omitempty"`
	Limit    int       `json:"limit"`
}

// RunsResponse is a list of runs.
type RunsResponse struct {
	Runs []*core.Run `json:"runs"`
}
