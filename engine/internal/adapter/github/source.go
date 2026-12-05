package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/core"
	gh "github.com/jgchn/jingles/engine/internal/github"
)

// Client is the GitHub reads a Source makes; *github.Client is one.
type Client interface {
	ListPRs(ctx context.Context, repo string) (*gh.Listing, error)
	ListIssues(ctx context.Context, repo string) (*gh.Listing, error)
	ListClosed(ctx context.Context, kind core.SubjectKind, repo string, since time.Time) (*gh.Listing, error)
	Snapshot(ctx context.Context, kind core.SubjectKind, ref gh.Ref, opts gh.SnapshotOptions) (core.Snapshot, error)
	// Recheck makes the next listing report ref as changed again.
	Recheck(kind core.SubjectKind, ref gh.Ref)
}

// Settings are a GitHub connection's settings, as adapter.Connection.Settings
// carries them (keyed as in config.yaml).
type Settings struct {
	Owner string   `json:"owner"` // my login: whose PRs are mine
	Repos []string `json:"repos"`
	// APIURL is GitHub's API root; default api.github.com. Tests point it at a
	// fake.
	APIURL string `json:"api_url"`
	Review struct {
		IncludeTeamRequests bool `json:"include_team_requests"`
	} `json:"review"`
}

// DecodeSettings reads a connection's settings into Settings.
func DecodeSettings(m map[string]any) (Settings, error) {
	var s Settings
	b, err := json.Marshal(m)
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	if err != nil {
		return s, fmt.Errorf("github settings: %w", err)
	}
	if s.Owner == "" {
		return s, errors.New("github settings: owner is required")
	}
	return s, nil
}

// Source is a GitHub connection's adapter.Source and adapter.Viewer.
type Source struct {
	client Client
	origin string
	set    Settings
	clock  core.Clock

	mu       sync.Mutex
	teamErrs []error // team list refreshes that failed, reported by the next Poll
}

var (
	_ adapter.Source = (*Source)(nil)
	_ adapter.Viewer = (*Source)(nil)
)

// NewSource is connection c's Source reading through client; clock nil means the
// system clock.
func NewSource(client Client, c adapter.Connection, clock core.Clock) (*Source, error) {
	set, err := DecodeSettings(c.Settings)
	if err != nil {
		return nil, err
	}
	if clock == nil {
		clock = core.SystemClock{}
	}
	return &Source{client: client, origin: c.Name, set: set, clock: clock}, nil
}

// open is Info.Open: a client over the connection's tokens, and its Source.
func open(_ context.Context, c adapter.Connection) (any, error) {
	set, err := DecodeSettings(c.Settings)
	if err != nil {
		return nil, err
	}
	secret := func(role string) string { return strings.TrimSpace(string(c.Secrets[role])) }
	tokens := gh.Tokens{Write: secret("write"), Read: secret("read"), Public: secret("public")}
	// A connection with only a write token reads with it too.
	snapToken := core.TokenRead
	if tokens.Read == "" {
		snapToken = core.TokenWrite
	}
	src := &Source{origin: c.Name, set: set, clock: core.SystemClock{}}
	client, err := gh.New(gh.Options{
		Owner: set.Owner, Origin: c.Name, Tokens: tokens, BaseURL: set.APIURL, SnapshotToken: snapToken,
		// Team lookups need Organization members read, which only the write token has.
		TeamsToken:   core.TokenWrite,
		OnTeamsError: src.teamsFailed,
	})
	if err != nil {
		return nil, err
	}
	src.client = client
	return src, nil
}

func (s *Source) teamsFailed(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.teamErrs = append(s.teamErrs, &adapter.Alert{Kind: "github", Err: err})
}

// Kinds is the pr and issue schemas.
func (s *Source) Kinds() []adapter.KindSchema { return []adapter.KindSchema{PR, Issue} }

// Poll lists each repo the watching agents' grants reach, and snapshots what
// changed, what w.Refresh names, and the open PRs whose state moves without
// updated_at. A repo that fails is reported and spares the others.
func (s *Source) Poll(ctx context.Context, w adapter.Watch) ([]adapter.Change, error) {
	s.mu.Lock()
	errs := s.teamErrs
	s.teamErrs = nil
	s.mu.Unlock()
	agents := slices.Sorted(maps.Keys(w.Agents))
	var out []adapter.Change
	for _, repo := range s.repos(w, agents) {
		refs, err := s.toSnapshot(ctx, w, repo)
		if err != nil {
			errs = append(errs, alert(fmt.Sprintf("Listing %s's %ss", repo, w.Kind), err))
			continue
		}
		var reached []string
		for _, a := range agents {
			if slices.Contains(s.grantRepos(w.Agents[a]), repo) {
				reached = append(reached, a)
			}
		}
		if w.Listed != nil {
			w.Listed(repo, reached)
		}
		for _, ref := range refs {
			key := gh.Key(s.origin, w.Kind, ref.Repo, ref.Number)
			snap, err := s.client.Snapshot(ctx, w.Kind, ref, gh.SnapshotOptions{IncludeTeams: s.set.Review.IncludeTeamRequests})
			if err != nil {
				// The listing counted the change as seen; look again next cycle.
				s.client.Recheck(w.Kind, ref)
				errs = append(errs, alert("Snapshotting "+key.String(), err))
				continue
			}
			out = append(out, adapter.Change{Key: key, Old: w.Last[key], New: keepMergeable(snap, w.Last[key]), Agents: reached})
		}
	}
	return out, errors.Join(errs...)
}

// View leaves the agent's ignore_checks ([]string) out of a PR's CI.
func (s *Source) View(snap core.Snapshot, options map[string]any) core.Snapshot {
	pr, ok := snap.(*gh.PR)
	ignore, _ := options["ignore_checks"].([]string)
	if !ok || len(ignore) == 0 {
		return snap
	}
	cp := *pr
	cp.CI = gh.ComputeCI(pr.CI.Checks, pr.CI.HeldRuns, ignore)
	return &cp
}

// grantRepos are the repos a grant reaches: its own, else the connection's.
func (s *Source) grantRepos(g adapter.Grant) []string {
	if len(g.Repos) > 0 {
		return g.Repos
	}
	return s.set.Repos
}

// repos are the repos any watching agent's grant reaches, in agent order.
func (s *Source) repos(w adapter.Watch, agents []string) []string {
	var repos []string
	for _, a := range agents {
		for _, r := range s.grantRepos(w.Agents[a]) {
			if !slices.Contains(repos, r) {
				repos = append(repos, r)
			}
		}
	}
	return repos
}

// toSnapshot is what to snapshot in repo this cycle: what the listing says changed,
// plus open subjects whose state moves without updated_at: those w.Refresh names,
// those whose CI is still in flight, and mine, whose base can move into a
// conflict (as today's poller fetches my PRs every cycle).
func (s *Source) toSnapshot(ctx context.Context, w adapter.Watch, repo string) ([]gh.Ref, error) {
	var listing *gh.Listing
	var err error
	if w.Kind == core.KindPR {
		listing, err = s.client.ListPRs(ctx, repo)
	} else {
		listing, err = s.client.ListIssues(ctx, repo)
	}
	if err != nil {
		return nil, err
	}
	keys, err := s.alsoSnapshot(ctx, w, repo, listing)
	if err != nil {
		// The listings counted their changes as seen; look again next cycle.
		for _, k := range keys {
			s.client.Recheck(w.Kind, k)
		}
		return nil, err
	}
	return keys, nil
}

// alsoSnapshot adds to what the listing says changed the subjects toSnapshot
// looks at without a change. On an error it returns what it gathered so far.
func (s *Source) alsoSnapshot(ctx context.Context, w adapter.Watch, repo string, listing *gh.Listing) ([]gh.Ref, error) {
	keys := slices.Clone(listing.Changed)
	add := func(k gh.Ref) {
		if slices.Contains(listing.Open, k) && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	// Recently closed subjects, for agents that watch them: what changed among
	// them is snapshotted too.
	if w.ClosedWithin > 0 {
		closed, err := s.client.ListClosed(ctx, w.Kind, repo, s.clock.Now().Add(-w.ClosedWithin))
		if err != nil {
			return keys, err
		}
		for _, k := range closed.Changed {
			if !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	for _, k := range w.Refresh {
		if ref := gh.RefOf(k); k.Origin == s.origin && k.Kind == w.Kind && ref.Repo == repo {
			if slices.Contains(listing.Open, ref) {
				add(ref)
			} else {
				// Not open now: the next listing reports it, closed or gone.
				s.client.Recheck(w.Kind, ref)
			}
		}
	}
	// Sorted as the store lists them, so the order does not depend on the map.
	for _, k := range slices.SortedFunc(maps.Keys(w.Last), func(a, b core.SubjectKey) int { return strings.Compare(a.String(), b.String()) }) {
		if pr, ok := w.Last[k].(*gh.PR); ok && pr.Repo == repo {
			moving := pr.CI.State == gh.CIPending || pr.CI.State == gh.CIAwaitingApproval || pr.Mergeable == "UNKNOWN"
			if moving || strings.EqualFold(pr.Author, s.set.Owner) {
				add(pr.Ref())
			}
		}
	}
	return keys, nil
}

// keepMergeable keeps a PR's last known mergeable while GitHub recomputes it
// (UNKNOWN) on the same head, as today: a conflict that flickers through UNKNOWN
// is one conflict, not two. A new head starts unknown.
func keepMergeable(snap, prev core.Snapshot) core.Snapshot {
	pr, ok := snap.(*gh.PR)
	if !ok || pr.Mergeable != "UNKNOWN" {
		return snap
	}
	old, ok := prev.(*gh.PR)
	if !ok || old.HeadSHA != pr.HeadSHA || old.Mergeable == "UNKNOWN" || old.Mergeable == "" {
		return snap
	}
	cp := *pr
	cp.Mergeable = old.Mergeable
	return &cp
}

// alert is a failed read as the core alerts it: github_auth when a token lacks a
// permission, which a person must fix, apart from passing failures.
func alert(what string, err error) error {
	kind := "github"
	if gh.IsForbidden(err) {
		kind = "github_auth"
	}
	return &adapter.Alert{Kind: kind, Err: fmt.Errorf("%s failed: %w", what, err)}
}
