package ghclient

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// Snapshot types: GitHub's PRs and issues, as the store keeps them.
const (
	TypePR    = "github.pr"
	TypeIssue = "github.issue"
)

func init() {
	core.RegisterSnapshot(TypePR, decodeAs[PR])
	core.RegisterSnapshot(TypeIssue, decodeAs[Issue])
}

func decodeAs[T any, P interface {
	*T
	core.Snapshot
}](b []byte) (core.Snapshot, error) {
	v := P(new(T))
	if err := json.Unmarshal(b, v); err != nil {
		return nil, err
	}
	return v, nil
}

// Key is the subject key of a PR or issue of repo on the connection origin
// (DefaultOrigin when ""). GitHub numbers PRs and issues from one sequence per
// repo, so the id is owner/name#number.
func Key(origin string, kind core.SubjectKind, repo string, number int) core.SubjectKey {
	if origin == "" {
		origin = DefaultOrigin
	}
	return core.SubjectKey{Origin: origin, Kind: kind, ID: fmt.Sprintf("%s#%d", repo, number)}
}

// Ref is the repo and number a GitHub subject key names.
type Ref struct {
	Repo   string
	Number int
}

func (r Ref) String() string { return fmt.Sprintf("%s#%d", r.Repo, r.Number) }

// RefOf reads the repo and number from a GitHub subject key; the zero Ref when
// the key is not one.
func RefOf(k core.SubjectKey) Ref {
	r, _ := ParseRef(k.ID)
	return r
}

// ParseRef parses "owner/name#number".
func ParseRef(s string) (Ref, error) {
	repo, num, ok := strings.Cut(s, "#")
	n, err := strconv.Atoi(num)
	if !ok || err != nil || n <= 0 || !core.ValidRepo(repo) {
		return Ref{}, fmt.Errorf("%q: want owner/name#number", s)
	}
	return Ref{Repo: repo, Number: n}, nil
}

// url is where a person looks at a PR or an issue.
func url(kind core.SubjectKind, repo string, number int) string {
	if kind == ghcore.KindIssue {
		return fmt.Sprintf("https://github.com/%s/issues/%d", repo, number)
	}
	return fmt.Sprintf("https://github.com/%s/pull/%d", repo, number)
}

// label is "name#123 title", as pings name a PR.
func subjectLabel(repo string, number int, title string) string {
	_, name, _ := strings.Cut(repo, "/")
	s := fmt.Sprintf("%s#%d", name, number)
	if title != "" {
		s += " " + title
	}
	return s
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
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
	// Origin is the connection the PR was read from.
	Origin      string
	Repo        string
	Number      int
	NodeID      string
	Title       string
	AuthorLogin string `json:"Author"` // stored under its old name
	HeadSHA     string // head commit sha; CEL sees it as version
	HeadRef     string // head branch name
	HeadRepo    string // owner/name of the head branch's repo; differs from Repo for forks
	Base        string // base branch name
	State       string // open | closed | merged
	Draft       bool
	// MERGEABLE | CONFLICTING | UNKNOWN, as GraphQL reports it.
	Mergeable string
	// The diff's size: lines added and deleted, and files changed.
	Additions, Deletions, Files int
	CI                          CI
	Labels                      []string
	// RequestedNow is a pending review request of me or my teams; RequestedEver
	// also counts requests GitHub has since dropped (the timeline).
	RequestedNow    bool
	RequestedEver   bool
	LastRequestedAt time.Time
	// HumanActivityAt is the newest comment or review without a Jingles marker;
	// CEL sees it as activity_at.
	HumanActivityAt time.Time
	// MentionedAt is the newest of those comments and reviews that someone other
	// than me posted mentioning me.
	MentionedAt time.Time
	UpdatedAt   time.Time
	ClosedAt    time.Time // zero while open
}

func (p *PR) Kind() core.SubjectKind { return ghcore.KindPR }
func (p *PR) Key() core.SubjectKey   { return Key(p.Origin, ghcore.KindPR, p.Repo, p.Number) }
func (p *PR) Ref() Ref               { return Ref{p.Repo, p.Number} }
func (p *PR) Type() string           { return TypePR }
func (p *PR) Version() string        { return p.HeadSHA }
func (p *PR) Open() bool             { return p.State == "open" }
func (p *PR) ClosedTime() time.Time  { return p.ClosedAt }
func (p *PR) Label() string          { return subjectLabel(p.Repo, p.Number, p.Title) }
func (p *PR) URL() string            { return url(ghcore.KindPR, p.Repo, p.Number) }
func (p *PR) Scope() string          { return p.Repo }
func (p *PR) Author() string         { return p.AuthorLogin }

// ActivityAt counts a review request as a person's act too, so it resets
// rounds as a comment does.
func (p *PR) ActivityAt() time.Time { return later(p.HumanActivityAt, p.LastRequestedAt) }

func (p *PR) CEL() map[string]any {
	return map[string]any{
		"kind":              string(ghcore.KindPR),
		"repo":              p.Repo,
		"number":            int64(p.Number),
		"node_id":           p.NodeID,
		"title":             p.Title,
		"author":            p.AuthorLogin,
		"version":           p.HeadSHA,
		"head_ref":          p.HeadRef,
		"head_repo":         p.HeadRepo,
		"base":              p.Base,
		"state":             p.State,
		"draft":             p.Draft,
		"mergeable":         p.Mergeable,
		"additions":         int64(p.Additions),
		"deletions":         int64(p.Deletions),
		"changed_files":     int64(p.Files),
		"ci":                p.CI.cel(),
		"labels":            anyList(p.Labels),
		"requested_now":     p.RequestedNow,
		"requested_ever":    p.RequestedEver,
		"last_requested_at": p.LastRequestedAt.UTC(),
		"activity_at":       p.HumanActivityAt.UTC(),
		"mentioned_at":      p.MentionedAt.UTC(),
		"updated_at":        p.UpdatedAt.UTC(),
		"closed_at":         p.ClosedAt.UTC(),
	}
}

// Issue is the issue snapshot.
type Issue struct {
	Origin      string // the connection the issue was read from
	Repo        string
	Number      int
	NodeID      string
	Title       string
	AuthorLogin string `json:"Author"` // stored under its old name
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
	// RecheckSlot counts the issues.recheck_every periods of an open issue of
	// mine, so a new one is a change triggers see; 0 on anyone else's.
	RecheckSlot int64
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

func (i *Issue) Kind() core.SubjectKind { return ghcore.KindIssue }
func (i *Issue) Key() core.SubjectKey   { return Key(i.Origin, ghcore.KindIssue, i.Repo, i.Number) }
func (i *Issue) Ref() Ref               { return Ref{i.Repo, i.Number} }
func (i *Issue) Type() string           { return TypeIssue }
func (i *Issue) Open() bool             { return i.State == "open" }
func (i *Issue) ClosedTime() time.Time  { return i.ClosedAt }
func (i *Issue) ActivityAt() time.Time  { return i.HumanActivityAt }
func (i *Issue) Label() string          { return subjectLabel(i.Repo, i.Number, i.Title) }
func (i *Issue) URL() string            { return url(ghcore.KindIssue, i.Repo, i.Number) }
func (i *Issue) Scope() string          { return i.Repo }
func (i *Issue) Author() string         { return i.AuthorLogin }

// Version is "" for issues: they have no commit.
func (i *Issue) Version() string { return "" }

func (i *Issue) CEL() map[string]any {
	asks := map[string]any{}
	for agent, a := range i.Asks {
		asks[agent] = a.cel()
	}
	return map[string]any{
		"kind":         string(ghcore.KindIssue),
		"repo":         i.Repo,
		"number":       int64(i.Number),
		"node_id":      i.NodeID,
		"title":        i.Title,
		"author":       i.AuthorLogin,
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
		"recheck_slot": i.RecheckSlot,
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
