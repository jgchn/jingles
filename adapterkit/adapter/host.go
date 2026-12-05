package adapter

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
)

// Host is what an adapter may ask of the controller it serves, through
// Connection.Host. It answers only about the calling connection. In-process it
// is the controller's own implementation; in an adapter's pod it is serve's
// client for the controller's host API, so adapter code is the same either way.
type Host interface {
	// Ledger is the Ledger of the in-flight API call callID, which the
	// controller holds while Handle runs. Adapter code uses Call.Log; serve
	// builds that from here.
	Ledger(callID string) (Ledger, error)
	// Verify runs a verify scope's script in a sandbox pod.
	Verify(ctx context.Context, req VerifyRequest) (bool, error)
	// Judge asks the LLM whether input meets criteria, which the controller
	// looks up by name in the agents ConfigMap run runID pinned.
	Judge(ctx context.Context, runID int64, criteria string, input []string) (bool, error)
	Runs
	Records
	// Alert reports text to the owner as an alert of kind, rate limited like
	// any engine alert.
	Alert(ctx context.Context, kind, text string) error
	StoreReader
}

// Runs is the part of the controller's store of runs and their audit an
// adapter uses. Lookups of what is not there fail with ErrNotFound.
type Runs interface {
	GetRun(ctx context.Context, id int64) (*core.Run, error)
	RunAudit(ctx context.Context, runID int64) ([]*core.AuditEntry, error)
	// SubjectAudit is the audit of agent's calls of action on key; "" matches
	// any agent or action.
	SubjectAudit(ctx context.Context, key core.SubjectKey, agent, action string) ([]*core.AuditEntry, error)
	// AppendAudit gives e its Seq and writes it; SettleAudit writes it again.
	AppendAudit(ctx context.Context, e *core.AuditEntry) error
	SettleAudit(ctx context.Context, e *core.AuditEntry) error
	MarkRunPushed(ctx context.Context, id int64) error
	// GetSubject is the stored snapshot of one of the connection's subjects.
	GetSubject(ctx context.Context, key core.SubjectKey) (core.Snapshot, error)
}

// Records is a small document store of the connection's own state (GitHub's
// review drafts and feedback), so the core keeps no table of any one adapter.
type Records interface {
	// GetRecord fails with ErrNotFound when there is none.
	GetRecord(ctx context.Context, collection, id string) (Record, error)
	// PutRecord writes r if the stored record's revision is r.Revision (0 for
	// one not stored yet), and returns it with its new revision; otherwise it
	// fails with ErrConflict.
	PutRecord(ctx context.Context, r Record) (Record, error)
	// DeleteRecord removes the record at revision; ErrConflict when it moved,
	// nil when it is already gone.
	DeleteRecord(ctx context.Context, collection, id string, revision int64) error
	// ListRecords is every record of collection, by id.
	ListRecords(ctx context.Context, collection string) ([]Record, error)
	// FindRecords is the records of collection whose value is an object with
	// field (a top-level key, letters, digits, and _) equal to value (a string,
	// number, or bool), by id.
	FindRecords(ctx context.Context, collection, field string, value any) ([]Record, error)
}

var recordFieldRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// ValidRecordField reports whether field may name FindRecords' field.
func ValidRecordField(field string) bool { return recordFieldRE.MatchString(field) }

// Record is one document of Records.
type Record struct {
	Collection string          `json:"collection"`
	ID         string          `json:"id"`
	Value      json.RawMessage `json:"value"`
	Revision   int64           `json:"revision"`
}

// FeedbackCollection is the collection of Records the core reads back: each
// record's value is a Feedback (it may carry more fields of the adapter's own),
// and the agent's next runs get it in their context, as RunContext.Feedback.
// GitHub's review feedback is one.
const FeedbackCollection = "feedback"

// Feedback is a record of FeedbackCollection: one signal about an agent's
// work, such as one of its review comments I deleted or edited.
type Feedback struct {
	Agent string `json:"agent"`
	RunID int64  `json:"run_id"`
	core.Feedback
}

// StoreReader is the bounded, read-only window on the engine's runs and audit
// that only the jingles connection is answered on, whatever its subjects. A
// window is at most MaxReadWindow long and a page at most MaxReadRows rows; the
// controller refuses wider ones. Its rows carry what a person sees in a summary
// and no transcript, prompt, token, or request body: a run has no TokenHash,
// AgentsConfigMap, or Version, and an entry no Method, Path, Body, Marker,
// ResponseID, or Version.
type StoreReader interface {
	// RunsQueued is the runs queued in [since, until), of agent unless "", with
	// ids after after, by id.
	RunsQueued(ctx context.Context, since, until time.Time, agent string, after int64, limit int) ([]*core.Run, error)
	// AuditBetween is the entries made in [since, until), of agent unless "",
	// after run afterRun's entry afterSeq, by run and seq.
	AuditBetween(ctx context.Context, since, until time.Time, agent string, afterRun int64, afterSeq, limit int) ([]*core.AuditEntry, error)
	// SubjectLabel is a stored subject's label and URL, of any connection;
	// ErrNotFound when the store has no snapshot of it.
	SubjectLabel(ctx context.Context, key core.SubjectKey) (label, url string, err error)
}

// StoreReader's bounds.
const (
	MaxReadWindow = 31 * 24 * time.Hour
	MaxReadRows   = 1000
)

// Errors a Host's methods return, so an adapter tells them apart wherever the
// Host runs.
var (
	ErrNotFound = errors.New("not found")
	ErrConflict = errors.New("revision conflict")
)
