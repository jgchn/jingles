// Package core holds the types shared across the engine and the small interfaces
// between its packages. It imports nothing else from this repo, so the engine and
// every adapter can depend on it.
package core

import (
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"
)

// SubjectKind is what kind of thing a subject is on its origin: a PR or an issue
// on GitHub. Each Source publishes its kinds (adapter.KindSchema).
type SubjectKind string

const (
	KindPR    SubjectKind = "pr"
	KindIssue SubjectKind = "issue"
)

// SubjectKey names what one run is about: its origin (the connection, or a
// built-in source, it comes from), its kind there, and an id the origin gives it,
// such as github/pr/inference-sim/blis#12. Keys never collide across origins, so
// two GitHub connections can watch the same repo name. The core never looks
// inside ID.
type SubjectKey struct {
	Origin string
	Kind   SubjectKind
	ID     string
}

func (k SubjectKey) String() string { return k.Origin + "/" + string(k.Kind) + "/" + k.ID }

// IsZero reports whether k names nothing.
func (k SubjectKey) IsZero() bool { return k == SubjectKey{} }

var (
	originRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	kindRE   = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
)

// ValidOrigin reports whether s can name an origin: a connection or built-in
// source name, lowercase words joined by -.
func ValidOrigin(s string) bool { return originRE.MatchString(s) }

// ParseSubjectKey parses "origin/kind/id".
func ParseSubjectKey(s string) (SubjectKey, error) {
	origin, rest, ok1 := strings.Cut(s, "/")
	kind, id, ok2 := strings.Cut(rest, "/")
	if !ok1 || !ok2 || !originRE.MatchString(origin) || !kindRE.MatchString(kind) || id == "" {
		return SubjectKey{}, fmt.Errorf("subject %q: want origin/kind/id", s)
	}
	return SubjectKey{Origin: origin, Kind: SubjectKind(kind), ID: id}, nil
}

// MarshalText makes a key its string form in JSON, also as a map key.
func (k SubjectKey) MarshalText() ([]byte, error) {
	if k.IsZero() {
		return []byte{}, nil
	}
	return []byte(k.String()), nil
}

func (k *SubjectKey) UnmarshalText(b []byte) error {
	if len(b) == 0 {
		*k = SubjectKey{}
		return nil
	}
	p, err := ParseSubjectKey(string(b))
	if err != nil {
		return err
	}
	*k = p
	return nil
}

// Value and Scan store a key as its string form.
func (k SubjectKey) Value() (driver.Value, error) { return k.String(), nil }

func (k *SubjectKey) Scan(src any) error {
	switch v := src.(type) {
	case string:
		return k.UnmarshalText([]byte(v))
	case []byte:
		return k.UnmarshalText(v)
	}
	return fmt.Errorf("cannot read a subject key from %T", src)
}

// ValidRepo reports whether s is "owner/name" with both parts non-empty.
func ValidRepo(s string) bool {
	owner, name, ok := strings.Cut(s, "/")
	return ok && owner != "" && name != "" && !strings.Contains(name, "/")
}

// Snapshot is what the engine knows about a subject at one moment. CEL sees CEL(),
// as old, new, and subject. Every source supplies the generic fields below, and
// the core's holds, retries, pings, rounds, and dormancy use only them.
type Snapshot interface {
	Key() SubjectKey
	// Type names the snapshot's Go type for the store (RegisterSnapshot), such as
	// github.pr.
	Type() string
	// Version is what a new version of the subject means to its source: a PR's
	// head commit; "" for kinds without one (an issue). Holds, one ping per
	// version, and retries ending on a new version key on it.
	Version() string
	// ActivityAt is when a person last acted on the subject, as its source counts
	// people (GitHub leaves out Jingles' marked comments): what resets rounds.
	ActivityAt() time.Time
	// Open reports whether the subject is open; ClosedTime is when it closed,
	// zero while open.
	Open() bool
	ClosedTime() time.Time
	// Label is a short name for messages ("blis#12 Fix the cache"), and URL where
	// a person looks at the subject ("" when it has no page).
	Label() string
	URL() string
	// Scope is the part of its origin the source lists on its own (a GitHub
	// repo): watched_since is kept per agent and scope.
	Scope() string
	// Author is who opened the subject, as its origin names people (a GitHub
	// login); "" when it has none (a schedule slot).
	Author() string
	CEL() map[string]any
}

// snapshotTypes decode stored snapshots by their Type.
var (
	snapshotMu    sync.RWMutex
	snapshotTypes = map[string]func([]byte) (Snapshot, error){}
)

// RegisterSnapshot lets the adapter's process decode snapshots of type typ
// (rpc.Local); an adapter registers its types in an init function.
func RegisterSnapshot(typ string, decode func([]byte) (Snapshot, error)) {
	snapshotMu.Lock()
	defer snapshotMu.Unlock()
	snapshotTypes[typ] = decode
}

// SnapshotRegistered reports whether snapshots of type typ can be decoded here.
func SnapshotRegistered(typ string) bool {
	snapshotMu.RLock()
	defer snapshotMu.RUnlock()
	return snapshotTypes[typ] != nil
}

// storedSnapshot is a snapshot as the store keeps it.
type storedSnapshot struct {
	Type  string          `json:"type"`
	Value json.RawMessage `json:"value"`
}

// EncodeSnapshot is snap as the store keeps it: its type and its JSON. nil is "".
func EncodeSnapshot(snap Snapshot) (string, error) {
	if snap == nil {
		return "", nil
	}
	v, err := json.Marshal(snap)
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(storedSnapshot{Type: snap.Type(), Value: v})
	return string(b), err
}

// DecodeSnapshot reads what EncodeSnapshot wrote; "" is nil.
func DecodeSnapshot(s string) (Snapshot, error) {
	if s == "" {
		return nil, nil
	}
	var st storedSnapshot
	if err := json.Unmarshal([]byte(s), &st); err != nil {
		return nil, err
	}
	snapshotMu.RLock()
	decode := snapshotTypes[st.Type]
	snapshotMu.RUnlock()
	if decode == nil {
		return nil, fmt.Errorf("stored snapshot of unknown type %q", st.Type)
	}
	return decode(st.Value)
}
