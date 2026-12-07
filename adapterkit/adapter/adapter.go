// Package adapter is the boundary between the core and the code for one kind of
// outside system (GitHub, Slack). The core knows adapters only through the four
// capability interfaces here and the Info each adapter reports.
//
// Every type that crosses the boundary is plain data, and an adapter is opened
// with only its own connection (Connection), never the global config. That
// keeps the door open to running an adapter as its own process, so one system's
// token never sits beside another's.
//
// The package imports only core, so the engine and every adapter can depend on it.
package adapter

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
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
	// the changes returned with it are still good. When ctx ends, Poll returns
	// what it has so far, with no error for what it did not get to, and looks
	// at the rest on the next Poll.
	Poll(ctx context.Context, w Watch) ([]Change, error)
}

// Viewer is a Source whose snapshots look different to agents with different
// source options, such as GitHub's ignore_checks, which leaves checks out of ci.
type Viewer interface {
	// View is snap as an agent with these options sees it; snap itself when the
	// options change nothing. Options are the agent's source settings, resolved,
	// as plain JSON data.
	View(snap core.Snapshot, options map[string]any) core.Snapshot
}

// Baseliner is a Source that can tell, from the origin itself, the version an
// agent last acted on. The core asks it at first sight (an empty database, a
// subject entering the grant), so a version already handled is not handled again.
type Baseliner interface {
	// LastActed is that version, or "" when there is none or the kind has none.
	LastActed(ctx context.Context, agent string, key core.SubjectKey) (string, error)
}

// Acknowledger lets the core answer a person's message on a held subject
// (hold.ack) so its author knows it was seen.
type Acknowledger interface {
	// Acknowledge reacts with reaction to each message on snap's subject since
	// since that a person wrote (not the owner, a bot, or Jingles) and that match
	// matches, unless the adapter holds its writes there for the owner (GitHub's
	// manual posting). It returns the newest acknowledged message's time, zero
	// when none, even with an error for what it could not acknowledge.
	Acknowledge(ctx context.Context, snap core.Snapshot, since time.Time, match *regexp.Regexp, reaction string) (time.Time, error)
}

// RunVars is a Source whose subjects carry facts a run's prompt names, such as
// GitHub's posting mode.
type RunVars interface {
	// RunVars are the prompt's $JINGLES_<NAME> values for a run on snap's
	// subject, keyed by lowercase name.
	RunVars(snap core.Snapshot) map[string]string
}

// EndActor carries out the end actions its adapter declares in Info.EndActions.
// The core checks the grant, the subject's kind, and that it is open before it
// calls Do.
type EndActor interface {
	// Do carries out action (its full name) for run, which ended; snap is the
	// subject's latest snapshot. It audits each write it makes, as api-proxy does,
	// and skips the action, with no error, where the adapter holds writes for the
	// owner (GitHub's manual posting).
	Do(ctx context.Context, action string, run Run, snap core.Snapshot) error
}

// Notifier delivers the engine's alerts and pings through the connection that
// config.yaml's alerts.connection names, so the alert sink holds no credential
// of its own.
type Notifier interface {
	// Notify sends text to `to`, a destination on the connection as alerts:
	// names it (a Slack connection's webhook, a GitHub issue owner/repo#N),
	// cut to what the destination takes (FitMessage). Its errors never carry a
	// credential.
	Notify(ctx context.Context, to, text string) error
}

// FitMessage is text cut to at most limit bytes, marked with "...". A link
// that ends text (where to look, as the engine's alerts end) stays whole when
// it fits in half the limit, so a long detail never cuts it off.
func FitMessage(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	var tail string
	if i := strings.LastIndexByte(text, ' '); i >= 0 {
		if w := text[i+1:]; (strings.HasPrefix(w, "https://") || strings.HasPrefix(w, "http://")) && len(w) <= limit/2 {
			tail = " " + w
		}
	}
	keep := max(limit-len(tail)-len("..."), 0)
	return strings.ToValidUTF8(text[:keep], "") + "..." + tail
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
	// Handle classifies the call, binds it, checks it against grant (the agent's
	// slice for this connection only), marks any write, and forwards it. It
	// fills in call.Log's entry as it goes (the action, the outcome), asks the
	// log to count the action before it sends anything, and the core writes the
	// entry once Handle returns. A call grant does not allow is refused with a
	// Response, not an error; an error means the outcome is unknown, and the
	// call is left for Settle.
	Handle(ctx context.Context, call Call, grant Grant) (Response, error)
	// Settle resolves audit entries the controller left pending or unknown (it
	// stopped mid call) by asking the outside system what happened. It sets the
	// outcome of each entry it resolves, in place, and the core writes those it
	// changed; an entry it cannot tell about yet keeps its outcome. It must be
	// safe to run again on the same entries.
	Settle(ctx context.Context, unknown []*AuditEntry) error
}

// Ledger is the core's audit log and per-run counts for one call. The adapter
// fills in Entry; the core owns writing it, so every adapter's calls are logged
// and counted alike.
type Ledger interface {
	// Entry is the call's audit entry. The core has set its run, path, and
	// method; the adapter sets the action as soon as it has classified the call.
	Entry() *core.AuditEntry
	// Count refuses (with a reason for the agent) when the run has already used
	// its grant's max: of Entry's action, counting the calls that went through
	// or may have. When there is a max it takes the run's lock and holds it
	// until Handle returns, so no other call of the run can pass the same count.
	Count(ctx context.Context) error
	// Pending writes Entry as pending, before anything is sent, so a crash
	// leaves a trace for Settle; it gives Entry its Seq. Its error means nothing
	// may be sent.
	Pending(ctx context.Context) error
	// Update writes Entry again after Pending, such as its marker before the
	// call goes out.
	Update(ctx context.Context) error
	// Settle writes an earlier entry of this connection that the adapter
	// settled while handling the call.
	Settle(ctx context.Context, e *core.AuditEntry) error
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

// Verifier runs a verify scope's script in a sandbox pod; the script's exit code
// is the answer. The core provides it, and an adapter whose scopes verify calls
// it with the source the script reads.
type Verifier interface {
	Verify(ctx context.Context, req VerifyRequest) (bool, error)
}

// VerifyRequest is one verify scope's call.
type VerifyRequest struct {
	Run *core.Run
	// Source is a directory on the controller's volume (the GitHub adapter's
	// mirror of the run's repo), which the script sees read-only.
	Source string
	Image  string // a key of images:; "" means sandbox
	Script string
	// Env holds the script's inputs by upper-case name (BASE, NEW), each already
	// checked against its declared shape.
	Env map[string]string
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
	// Closed is the stored snapshot of each subject closed within ClosedWithin,
	// so a source that lost its memory (a restart) knows which it has seen.
	Closed map[core.SubjectKey]core.Snapshot
	// Listed, when set, hears of each scope (Snapshot.Scope) Poll listed, with
	// the agents whose grant reaches it, before any of its changes: an agent
	// watches a scope from its first listing, even an empty one.
	Listed func(scope string, agents []string)
	// Options are each watching agent's source settings from its agent file, for
	// a source whose subjects depend on them (the schedule's cron); absent for an
	// agent with none.
	Options map[string]any
	// Now is the core's clock at this Poll, for a source that computes subjects
	// from time.
	Now time.Time
	// Unfinished reports whether a subject has a run that has not reached a final
	// state: queued, running, or failed with a retry to come. A source that
	// closes subjects on its own (a schedule slot) keeps them open until then.
	Unfinished func(core.SubjectKey) bool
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
	// Run is the calling run; its subject may be on another connection.
	Run      *core.Run
	Method   string
	Path     string // after /<connection>, unescaped
	RawPath  string // Path as sent, when it had escapes; else ""
	RawQuery string
	Header   http.Header
	Body     []byte
	Log      Ledger
}

// Own reports whether the call's subject is on connection conn, the one
// connection where a call may be bound to the subject.
func (c Call) Own(conn string) bool { return c.Run.Subject.Origin == conn }

// Grant is the slice of one agent's grant for one connection.
type Grant struct {
	Agent    string
	Subjects string // CEL over subject; empty means any
	// Scope is the part of the connection's scope the grant reaches; empty
	// means all of it.
	Scope []string
	Read  []Act // no scopes
	Act   []Act
}

// Act is one action the grant allows under read: or act:.
type Act struct {
	Action string
	Scope  string // empty means none
	Max    int    // 0 means no cap
	// Target is the entry's own target: subject (the default) or one of its
	// action's Targets. Off the subject's own connection a read names one, and a
	// write reaches what its scope's target names; on it a scope's target does
	// not apply, so the write is bound to the subject.
	Target string
}

// Response is what the proxy returns to the agent.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
	// Action is the action the call was classified as, "" when it was not.
	Action string
}

// AuditEntry is a logged call, as Settle sees it.
type AuditEntry = core.AuditEntry

// Run is a run as Workspace and EndActor see it.
type Run struct {
	ID       int64
	Agent    string
	Subject  core.SubjectKey
	Version  string
	Checkout core.Checkout
	// Worktree is the directory the core keeps for the subject's checkout, for a
	// Workspace to mount and fill; "" when the run's runtime gets none (a script).
	Worktree string
}

// PodPatch is what a Workspace adds to a run's pod.
type PodPatch struct {
	Env    map[string]string
	Mounts []Mount
	// Identity, when set, is who the run's commits are authored as unless
	// config.yaml's commit: says otherwise (GitHub's noreply address).
	Identity *core.Identity `json:",omitempty"`
}

// Mount is a directory the pod sees.
type Mount = core.Mount
