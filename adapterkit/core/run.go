package core

import (
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// RunStatus is where a run is in its life.
type RunStatus string

const (
	RunQueued    RunStatus = "queued"
	RunRunning   RunStatus = "running"
	RunSucceeded RunStatus = "succeeded" // ended with a known result line
	RunFailed    RunStatus = "failed"    // crashed, timed out, or no known result line
	RunCanceled  RunStatus = "canceled"
)

// Active reports whether a run still counts toward the one-run-per-subject rule
// and the global cap.
func (s RunStatus) Active() bool { return s == RunQueued || s == RunRunning }

// Run is one execution of an agent on one subject.
type Run struct {
	ID      int64
	Agent   string
	Subject SubjectKey
	Trigger string // the trigger name, "first_sight", or "next" from another agent
	// Version is the subject's version when the run was queued (a PR's head
	// commit): a hold on it is spent when the run ends, and a newer one ends a
	// retry.
	Version string
	Status  RunStatus
	// EndState is the result line's value (READY, DONE, ...); Detail is the text in
	// its trailing parentheses.
	EndState string
	Detail   string
	// AgentsConfigMap is the agents ConfigMap the run pinned when it was queued.
	AgentsConfigMap string
	// TokenHash is the hex sha256 of the per-run token; the token itself is never stored.
	TokenHash string
	Pushed    bool // a pr.push or create-ref push landed
	CostUSD   float64
	Error     string
	CreatedAt time.Time
	StartedAt time.Time // zero until running
	EndedAt   time.Time // zero while active
}

// AuditOutcome is what became of one call an agent made through api-proxy.
type AuditOutcome string

const (
	AuditPending AuditOutcome = "pending" // allowed and being sent
	AuditOK      AuditOutcome = "ok"
	AuditFailed  AuditOutcome = "failed"  // the system answered with an error
	AuditUnknown AuditOutcome = "unknown" // timeout, 5xx, or a crash: settled at startup
	AuditRefused AuditOutcome = "refused" // the engine said no
)

// AuditEntry records one call, allowed or not. Seq numbers a run's calls from 1 and
// is the call= field of the marker.
type AuditEntry struct {
	RunID   int64
	Seq     int
	At      time.Time
	Agent   string
	Subject SubjectKey
	Action  string // resource.action, or "" when nothing matched
	Method  string
	Path    string
	// Summary is a short human-readable account of the request; Body is the
	// normalized body text that was posted, for idempotency and audit fetches.
	Summary string
	Body    string
	Outcome AuditOutcome
	Reason  string // why it was refused or failed
	Marker  string // the marker line appended to the body, if any
	Status  int    // the system's HTTP status, 0 if never sent
	// ResponseID and ResponseURL identify what the call created (a comment's id, a
	// review's node id, its html_url).
	ResponseID  string
	ResponseURL string
	// Version is the subject version the call left, for a call that makes one (a
	// push): the engine tells its own new versions from a person's by it.
	Version string
}

// HashToken is how a per-run token is stored (Run.TokenHash): hex sha256.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
