// Package adapter is the boundary between the core and the code for one kind of
// outside system (GitHub, Slack). The core knows adapters only through the four
// capability interfaces here and the registry of compiled-in adapters.
//
// Every type that crosses the boundary is plain data, and an adapter is opened
// with only its own connection's settings, secrets, and grant slice, never the
// global config. That keeps the door open to running an adapter as its own
// process, so one system's token never sits beside another's.
//
// The package imports only core, so any engine package can depend on it.
package adapter

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

// Source lists an origin's subjects and gives each a snapshot for triggers.
type Source interface {
	// Kinds returns the schema of each kind the source emits. It must equal the
	// adapter's Info.Kinds, and every field a snapshot's CEL() emits must be in its
	// kind's schema with that type, since agent files are checked against it.
	Kinds() []KindSchema
	// Poll returns the subjects of w.Kind it looked at again: those that changed
	// since the last Poll, those in w.Refresh, and any whose state moves without
	// the origin saying so (GitHub CI in flight). A returned New may equal its
	// Old; triggers compare them. Snapshots in Last and absent from the listing are
	// left out, not reported as gone. Poll is called once per kind for all the
	// agents watching it, since a listing reports each change once. An error
	// reports what it could not look at (as *Alert when it has an alert kind);
	// the changes returned with it are still good.
	Poll(ctx context.Context, w Watch) ([]Change, error)
}

// Viewer is a Source whose snapshots look different to agents with different
// source options, such as GitHub's ignore_checks, which leaves checks out of ci.
type Viewer interface {
	// View is snap as an agent with these options sees it; snap itself when the
	// options change nothing. Options are the agent's source settings, resolved.
	View(snap core.Snapshot, options map[string]any) core.Snapshot
}

// Alert is an error a Source or another capability returns that the core
// reports as an alert of Kind (alerts are rate limited per kind).
type Alert struct {
	Kind string
	Err  error
}

func (a *Alert) Error() string { return a.Err.Error() }
func (a *Alert) Unwrap() error { return a.Err }

// API handles agents' calls that the proxy routes to the connection.
type API interface {
	// Handle classifies the call, binds it to the run's subject, checks it
	// against grant (the agent's slice for this connection only), marks any
	// write, and forwards it. A call grant does not allow is refused with a
	// Response, not an error; an error means the outcome is unknown, and the
	// call is left for Settle.
	Handle(ctx context.Context, call Call, grant Grant) (Response, error)
	// Settle resolves audit entries whose outcome is unknown (the controller
	// stopped mid call) by asking the outside system what happened. It must be
	// safe to run again on the same entries.
	Settle(ctx context.Context, unknown []AuditEntry) error
}

// Workspace prepares a run's pod.
type Workspace interface {
	// Prepare returns what the run's pod needs from this connection (mounts, a
	// checkout). It must be idempotent: a launch adopted after a crash prepares
	// the same run again.
	Prepare(ctx context.Context, run Run) (PodPatch, error)
	// Cleanup removes what Prepare made once the run is over. It must succeed
	// when Prepare never ran or Cleanup already did.
	Cleanup(ctx context.Context, run Run) error
}

// Upkeep is background work and startup recovery.
type Upkeep interface {
	// Tick does one round of background work (review delivery, say). It must
	// return promptly when ctx is done.
	Tick(ctx context.Context) error
	// Reconcile runs once at startup, before any run launches, and repairs what
	// a crash left half done.
	Reconcile(ctx context.Context) error
}

// Watch is what one Poll looks at.
type Watch struct {
	Kind core.SubjectKind
	// ClosedWithin also lists subjects closed this recently, for the agents that
	// watch closed ones. Zero means open only.
	ClosedWithin time.Duration
	// Agents are the agents watching, with their grant on the connection, which
	// may reach only part of it (some GitHub repos).
	Agents map[string]Grant
	// Refresh are subjects to look at again even without a change, such as those
	// an agent holds a run for, or whose last change the core failed to handle.
	Refresh []core.SubjectKey
	// Last is each open subject's snapshot from the previous Poll.
	Last map[core.SubjectKey]core.Snapshot
	// Listed, when set, hears of each scope (Snapshot.Scope) Poll listed, with
	// the agents whose grant reaches it, before any of its changes: an agent
	// watches a scope from its first listing, even an empty one.
	Listed func(scope string, agents []string)
}

// Change is one subject Poll looked at.
type Change struct {
	Key core.SubjectKey
	Old core.Snapshot // nil when the subject is not in Last
	New core.Snapshot
	// Agents are the agents of Watch.Agents whose grant reaches the subject,
	// sorted.
	Agents []string
}

// Call is one request an agent sent through the proxy to /<connection>/...
type Call struct {
	RunID   string
	Agent   string
	Subject core.SubjectKey // the run's subject, which may be on another origin
	Method  string
	Path    string // after /<connection>
	Header  http.Header
	Body    []byte
}

// Grant is the slice of one agent's grant for one connection.
type Grant struct {
	Agent    string
	Subjects string // CEL over subject; empty means any
	// Repos are the connection's repos the grant reaches (GitHub); empty means
	// all of them.
	Repos []string
	Read  []Act // no scopes
	Act   []Act
}

// Act is one action the grant allows under read: or act:.
type Act struct {
	Action string
	Scope  string // empty means none
	Max    int    // 0 means no cap
	// Target is what a call may reach: subject (the default) or repo. Off the
	// subject's own connection a read's is repo, the connection's repos, and a
	// write's comes from its scope.
	Target string
}

// Response is what the proxy returns to the agent, and what it audits.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	// Action is the action the call was classified as, for the audit log.
	Action string
}

// AuditEntry is a logged call, as Settle sees it.
type AuditEntry struct {
	ID      int64
	RunID   string
	Action  string
	Subject core.SubjectKey
	Detail  json.RawMessage // what the adapter recorded to settle it later
}

// Run is a run as Workspace sees it.
type Run struct {
	ID       string
	Agent    string
	Subject  core.SubjectKey
	Version  string
	Checkout core.Checkout
}

// PodPatch is what a Workspace adds to a run's pod.
type PodPatch struct {
	Env    map[string]string
	Mounts []Mount
}

// Mount is a directory the pod sees.
type Mount struct {
	Source   string // a path on the controller's volume
	Path     string // where the pod sees it
	ReadOnly bool
}
