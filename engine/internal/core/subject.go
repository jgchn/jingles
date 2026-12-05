// Package core holds the types shared across the engine and the small interfaces
// between its packages. It imports nothing else from the engine, so every package
// can depend on it.
package core

import (
	"fmt"
	"strconv"
	"strings"
	"time"
)

// SubjectKind is what an agent watches and acts on.
type SubjectKind string

const (
	KindPR    SubjectKind = "pr"
	KindIssue SubjectKind = "issue"
)

// Valid reports whether k is a kind the engine snapshots.
func (k SubjectKind) Valid() bool { return k == KindPR || k == KindIssue }

// SubjectKey names a PR or issue. GitHub numbers PRs and issues from one sequence
// per repo, so the repo and number alone are unique.
type SubjectKey struct {
	Repo   string // owner/name
	Number int
}

func (k SubjectKey) String() string { return fmt.Sprintf("%s#%d", k.Repo, k.Number) }

// ParseSubjectKey parses "owner/name#number".
func ParseSubjectKey(s string) (SubjectKey, error) {
	repo, num, ok := strings.Cut(s, "#")
	n, err := strconv.Atoi(num)
	if !ok || err != nil || n <= 0 || !ValidRepo(repo) {
		return SubjectKey{}, fmt.Errorf("subject %q: want owner/name#number", s)
	}
	return SubjectKey{Repo: repo, Number: n}, nil
}

// ValidRepo reports whether s is "owner/name" with both parts non-empty.
func ValidRepo(s string) bool {
	owner, name, ok := strings.Cut(s, "/")
	return ok && owner != "" && name != "" && !strings.Contains(name, "/")
}

// Snapshot is what the engine knows about a subject at one moment. CEL sees CEL(),
// as old, new, and subject.
type Snapshot interface {
	Kind() SubjectKind
	Key() SubjectKey
	// Version is what a new version of the subject means to its source: a PR's
	// head commit; "" for kinds without one (an issue). Holds, one ping per
	// version, and retries ending on a new version key on it.
	Version() string
	CEL() map[string]any
}

// CI states as DESIGN.md 4.3 computes them, plus none for a head with no checks.
const (
	CISuccess          = "success"
	CIFailure          = "failure"
	CIPending          = "pending"
	CINone             = "none"
	CIAwaitingApproval = "awaiting_approval"
)

// CheckRun is the newest run of one check name in one suite.
type CheckRun struct {
	Name       string
	Status     string // queued | in_progress | completed
	Conclusion string // success | failure | ... ; "" until completed
}

// HeldRun is a pull_request Actions run on the head that waits for a maintainer.
type HeldRun struct {
	ID   int64
	Name string // the workflow's name
	Path string // its file, e.g. .github/workflows/ci.yml
}

// CI is a head's CI state after superseded runs and ignored checks are left out.
type CI struct {
	State    string // one of the CI* constants
	Checks   []CheckRun
	HeldRuns []HeldRun
}

func (c CI) cel() map[string]any {
	checks := make([]any, len(c.Checks))
	for i, r := range c.Checks {
		checks[i] = map[string]any{"name": r.Name, "status": r.Status, "conclusion": r.Conclusion}
	}
	held := make([]any, len(c.HeldRuns))
	for i, r := range c.HeldRuns {
		held[i] = map[string]any{"id": r.ID, "name": r.Name, "path": r.Path}
	}
	state := c.State
	if state == "" {
		state = CINone
	}
	return map[string]any{"state": state, "checks": checks, "held_runs": held}
}

// PR is the pr snapshot. Times are zero when the event never happened, so CEL
// comparisons like new.last_requested_at > old.last_requested_at need no null checks.
type PR struct {
	Repo     string
	Number   int
	NodeID   string
	Title    string
	Author   string
	HeadSHA  string // head commit sha; CEL sees it as version
	HeadRef  string // head branch name
	HeadRepo string // owner/name of the head branch's repo; differs from Repo for forks
	Base     string // base branch name
	State    string // open | closed | merged
	Draft    bool
	// MERGEABLE | CONFLICTING | UNKNOWN, as GraphQL reports it.
	Mergeable string
	CI        CI
	Labels    []string
	// RequestedNow is a pending review request of me or my teams; RequestedEver
	// also counts requests GitHub has since dropped (the timeline).
	RequestedNow    bool
	RequestedEver   bool
	LastRequestedAt time.Time
	// HumanActivityAt is the newest comment or review without a Jingles marker;
	// CEL sees it as activity_at.
	HumanActivityAt time.Time
	UpdatedAt       time.Time
	ClosedAt        time.Time // zero while open
}

func (p *PR) Kind() SubjectKind { return KindPR }
func (p *PR) Key() SubjectKey   { return SubjectKey{Repo: p.Repo, Number: p.Number} }
func (p *PR) Version() string   { return p.HeadSHA }

func (p *PR) CEL() map[string]any {
	return map[string]any{
		"kind":              string(KindPR),
		"repo":              p.Repo,
		"number":            int64(p.Number),
		"node_id":           p.NodeID,
		"title":             p.Title,
		"author":            p.Author,
		"version":           p.HeadSHA,
		"head_ref":          p.HeadRef,
		"head_repo":         p.HeadRepo,
		"base":              p.Base,
		"state":             p.State,
		"draft":             p.Draft,
		"mergeable":         p.Mergeable,
		"ci":                p.CI.cel(),
		"labels":            anyList(p.Labels),
		"requested_now":     p.RequestedNow,
		"requested_ever":    p.RequestedEver,
		"last_requested_at": p.LastRequestedAt.UTC(),
		"activity_at":       p.HumanActivityAt.UTC(),
		"updated_at":        p.UpdatedAt.UTC(),
		"closed_at":         p.ClosedAt.UTC(),
	}
}

// Issue is the issue snapshot.
type Issue struct {
	Repo        string
	Number      int
	NodeID      string
	Title       string
	Author      string
	State       string // open | closed
	StateReason string // completed | not_planned | reopened | ""
	Labels      []string
	Assignees   []string
	// BodyHash is a short hash of the body, so an edit is a change triggers see.
	BodyHash string
	// Asks holds, by agent, its newest comment here that mentions someone other
	// than me: how an agent asks a person something, the way the consented scope
	// reads an ask. A reaction does not move updated_at, so a trigger that waits on
	// one needs a hold, which re-snapshots the subject every cycle.
	Asks            map[string]Ask
	HumanActivityAt time.Time
	CreatedAt       time.Time
	UpdatedAt       time.Time
	ClosedAt        time.Time // zero while open
	ClosedBy        string    // who closed it last; "" while open
}

// ReactionContents are GitHub's reaction contents, as REST names them.
var ReactionContents = []string{"+1", "-1", "laugh", "confused", "heart", "hooray", "rocket", "eyes"}

// Ask is a Jingles comment that mentions people.
type Ask struct {
	CommentID int64
	Mentions  []string // logins, never mine
	CreatedAt time.Time
	Reactions map[string]int // count by content, from GitHub's rollup
}

func (a Ask) cel() map[string]any {
	reactions := map[string]any{}
	for _, c := range ReactionContents {
		reactions[c] = int64(a.Reactions[c]) // every content, so CEL can index any
	}
	return map[string]any{
		"comment_id": a.CommentID, "mentions": anyList(a.Mentions),
		"created_at": a.CreatedAt.UTC(), "reactions": reactions,
	}
}

func (i *Issue) Kind() SubjectKind { return KindIssue }
func (i *Issue) Key() SubjectKey   { return SubjectKey{Repo: i.Repo, Number: i.Number} }

// Version is "" for issues: they have no commit.
func (i *Issue) Version() string { return "" }

func (i *Issue) CEL() map[string]any {
	asks := map[string]any{}
	for agent, a := range i.Asks {
		asks[agent] = a.cel()
	}
	return map[string]any{
		"kind":         string(KindIssue),
		"repo":         i.Repo,
		"number":       int64(i.Number),
		"node_id":      i.NodeID,
		"title":        i.Title,
		"author":       i.Author,
		"state":        i.State,
		"state_reason": i.StateReason,
		"labels":       anyList(i.Labels),
		"assignees":    anyList(i.Assignees),
		"body_hash":    i.BodyHash,
		"asks":         asks,
		"activity_at":  i.HumanActivityAt.UTC(),
		"created_at":   i.CreatedAt.UTC(),
		"updated_at":   i.UpdatedAt.UTC(),
		"closed_at":    i.ClosedAt.UTC(),
		"closed_by":    i.ClosedBy,
	}
}

// anyList gives CEL a []any, which it reads as a list of dyn; a nil slice becomes
// an empty list rather than null.
func anyList(s []string) []any {
	out := make([]any, len(s))
	for i, v := range s {
		out[i] = v
	}
	return out
}
