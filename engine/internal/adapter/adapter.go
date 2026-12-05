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
	// Poll returns the subjects of w.Kind that changed since w.Last, with the old
	// snapshot (nil when the subject is new to w.Last) and the new one. Snapshots
	// in Last and absent from the origin's listing are left out, not reported as
	// gone. On error the caller keeps w.Last as it was, so Poll must not return
	// partial results alongside an error.
	Poll(ctx context.Context, w Watch) ([]Change, error)
}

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
	// ClosedWithin also lists subjects closed this recently. Zero means open only.
	ClosedWithin time.Duration
	// Options are the agent's source: settings the adapter defines, such as
	// GitHub's ignore_checks.
	Options map[string]string
	// Last is each subject's snapshot from the previous Poll.
	Last map[core.SubjectKey]core.Snapshot
}

// Change is one subject whose snapshot changed.
type Change struct {
	Key core.SubjectKey
	Old core.Snapshot // nil at first sight
	New core.Snapshot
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
	Read     []Act  // no scopes
	Act      []Act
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
