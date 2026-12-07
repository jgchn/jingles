package github

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/policy"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// Client is the GitHub reads a Source makes; *github.Client is one.
type Client interface {
	ListPRs(ctx context.Context, repo string) (*ghclient.Listing, error)
	ListIssues(ctx context.Context, repo string) (*ghclient.Listing, error)
	ListClosed(ctx context.Context, kind core.SubjectKind, repo string, since time.Time) (*ghclient.Listing, error)
	Snapshot(ctx context.Context, kind core.SubjectKind, ref ghclient.Ref, opts ghclient.SnapshotOptions) (core.Snapshot, error)
	// Recheck makes the next listing report ref as changed again.
	Recheck(kind core.SubjectKind, ref ghclient.Ref)
	// Seed tells the listings what the core stored, so a fresh client does not
	// report every subject as changed.
	Seed(stored map[core.SubjectKey]core.Snapshot)
	// PRMoved reports whether the open PR reads otherwise than prev, cheaper
	// than a snapshot.
	PRMoved(ctx context.Context, prev *ghclient.PR) (bool, error)
}

// Source is a GitHub connection's adapter.Source and adapter.Viewer.
type Source struct {
	client Client
	origin string
	set    Settings
	values map[string]any // CEL's config, where ignore_checks keys point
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
	set, err := SettingsOf(c)
	if err != nil {
		return nil, err
	}
	if clock == nil {
		clock = core.SystemClock{}
	}
	return &Source{client: client, origin: c.Name, set: set, values: c.Values, clock: clock}, nil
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
// updated_at. A repo that fails is reported and spares the others. When ctx
// ends, Poll returns what it snapshotted and rechecks what it did not, so the
// next Poll goes on from there.
func (s *Source) Poll(ctx context.Context, w adapter.Watch) ([]adapter.Change, error) {
	s.mu.Lock()
	errs := s.teamErrs
	s.teamErrs = nil
	s.mu.Unlock()
	s.client.Seed(w.Last)
	s.client.Seed(w.Closed)
	agents := slices.Sorted(maps.Keys(w.Agents))
	var out []adapter.Change
repos:
	for _, repo := range s.repos(w, agents) {
		refs, polled, err := s.toSnapshot(ctx, w, repo)
		if outOfTime(ctx, err) {
			s.recheckRefresh(w, out)
			break
		}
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
		// The listing counted its changes as seen; on a failure, look again next
		// cycle. A polled ref is polled again anyway.
		recheck := func(refs ...ghclient.Ref) {
			for _, r := range refs {
				if _, ok := polled[r]; !ok {
					s.client.Recheck(w.Kind, r)
				}
			}
		}
		for i, ref := range refs {
			key := ghclient.Key(s.origin, w.Kind, ref.Repo, ref.Number)
			var snap core.Snapshot
			moved := true
			if prev := polled[ref]; prev != nil {
				moved, err = s.client.PRMoved(ctx, prev)
				if err == nil && !moved {
					continue
				}
			}
			if moved {
				snap, err = s.client.Snapshot(ctx, w.Kind, ref, ghclient.SnapshotOptions{IncludeTeams: s.set.Review.IncludeTeamRequests})
			}
			if err != nil {
				recheck(ref)
				if outOfTime(ctx, err) {
					recheck(refs[i+1:]...)
					s.recheckRefresh(w, out)
					break repos
				}
				errs = append(errs, alert("Snapshotting "+key.String(), err))
				continue
			}
			snap = s.withRecheckSlot(keepMergeable(snap, w.Last[key]))
			out = append(out, adapter.Change{Key: key, Old: w.Last[key], New: snap, Agents: reached})
		}
	}
	return out, errors.Join(errs...)
}

// recheckRefresh rechecks the w.Refresh keys of this connection and kind that
// out does not hold, so the next Poll snapshots them even in repos this one
// never reached: the engine forgets w.Refresh after each Poll.
func (s *Source) recheckRefresh(w adapter.Watch, out []adapter.Change) {
	for _, k := range w.Refresh {
		if k.Origin == s.origin && k.Kind == w.Kind && !slices.ContainsFunc(out, func(c adapter.Change) bool { return c.Key == k }) {
			s.client.Recheck(w.Kind, ghclient.RefOf(k))
		}
	}
}

// outOfTime reports whether err is Poll running out of time rather than a
// failure to alert: ctx ended, or a wait would outlast it.
func outOfTime(ctx context.Context, err error) bool {
	return err != nil && (ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded))
}

// OptIgnoreChecks is the source option naming a config key (such as
// review.ignore_checks) that lists checks to leave out of a PR's CI.
const OptIgnoreChecks = "ignore_checks"

// checkListKeys are the config keys ignore_checks may name: the connection's
// settings that CheckSettings makes a list of check names, so a source's key
// always holds one.
var checkListKeys = []string{"review.ignore_checks"}

// Options is Info.Options: a source takes ignore_checks only, a config key that
// View looks up in the connection's config.
func Options(_ core.SubjectKind, _ time.Duration, o map[string]any) (map[string]any, error) {
	var errs []error
	for _, k := range slices.Sorted(maps.Keys(o)) {
		if k != OptIgnoreChecks {
			errs = append(errs, fmt.Errorf("%s: a github source takes no %s", k, k))
		}
	}
	if v, ok := o[OptIgnoreChecks]; ok {
		if key, isStr := v.(string); !isStr || !policy.ConfigKey(key) {
			errs = append(errs, fmt.Errorf("ignore_checks must be a config.yaml key, got %v", v))
		} else if !slices.Contains(checkListKeys, key) {
			errs = append(errs, fmt.Errorf("ignore_checks: %s does not list check names; name %s", key, strings.Join(checkListKeys, " or ")))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return o, nil
}

// View leaves the checks the agent's ignore_checks key lists in the
// connection's config (its review.ignore_checks) out of a PR's CI. Options and
// CheckSettings make the key one that holds a list; a key that holds none
// anyway ignores nothing, so CI never reads greener than it is.
func (s *Source) View(snap core.Snapshot, options map[string]any) core.Snapshot {
	pr, ok := snap.(*ghclient.PR)
	key, _ := options[OptIgnoreChecks].(string)
	if !ok || key == "" {
		return snap
	}
	ignore, err := policy.StringList(s.values, key)
	if err != nil || len(ignore) == 0 {
		return snap
	}
	cp := *pr
	cp.CI = ghclient.ComputeCI(pr.CI.Checks, pr.CI.HeldRuns, ignore)
	return &cp
}

// grantRepos are the repos a grant reaches: its own, else the connection's.
func (s *Source) grantRepos(g adapter.Grant) []string {
	if len(g.Scope) > 0 {
		return g.Scope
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
// conflict (as today's poller fetches my PRs every cycle). It also returns those
// it polls only for what is stored; those of mine that need only their pull read
// first map to their stored PR.
func (s *Source) toSnapshot(ctx context.Context, w adapter.Watch, repo string) ([]ghclient.Ref, map[ghclient.Ref]*ghclient.PR, error) {
	var listing *ghclient.Listing
	var err error
	if w.Kind == ghcore.KindPR {
		listing, err = s.client.ListPRs(ctx, repo)
	} else {
		listing, err = s.client.ListIssues(ctx, repo)
	}
	if err != nil {
		return nil, nil, err
	}
	keys, polled, err := s.alsoSnapshot(ctx, w, repo, listing)
	if err != nil {
		// The listings counted their changes as seen; look again next cycle.
		for _, k := range keys {
			s.client.Recheck(w.Kind, k)
		}
		return nil, nil, err
	}
	return keys, polled, nil
}

// alsoSnapshot adds to what the listing says changed the subjects toSnapshot
// looks at without a change. On an error it returns what it gathered so far.
func (s *Source) alsoSnapshot(ctx context.Context, w adapter.Watch, repo string, listing *ghclient.Listing) ([]ghclient.Ref, map[ghclient.Ref]*ghclient.PR, error) {
	keys := slices.Clone(listing.Changed)
	add := func(k ghclient.Ref) {
		if slices.Contains(listing.Open, k) && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	// Recently closed subjects, for agents that watch them: what changed among
	// them is snapshotted too.
	if w.ClosedWithin > 0 {
		closed, err := s.client.ListClosed(ctx, w.Kind, repo, s.clock.Now().Add(-w.ClosedWithin))
		if err != nil {
			return keys, nil, err
		}
		for _, k := range closed.Changed {
			if !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	for _, k := range w.Refresh {
		if ref := ghclient.RefOf(k); k.Origin == s.origin && k.Kind == w.Kind && ref.Repo == repo {
			if slices.Contains(listing.Open, ref) {
				add(ref)
			} else {
				// Not open now: the next listing reports it, closed or gone.
				s.client.Recheck(w.Kind, ref)
			}
		}
	}
	// Sorted as the store lists them, so the order does not depend on the map.
	polled := map[ghclient.Ref]*ghclient.PR{}
	poll := func(k ghclient.Ref, prev *ghclient.PR) {
		if slices.Contains(listing.Open, k) && !slices.Contains(keys, k) {
			keys = append(keys, k)
			polled[k] = prev
		}
	}
	for _, k := range slices.SortedFunc(maps.Keys(w.Last), func(a, b core.SubjectKey) int { return strings.Compare(a.String(), b.String()) }) {
		if pr, ok := w.Last[k].(*ghclient.PR); ok && pr.Repo == repo {
			moving := pr.CI.State == ghclient.CIPending || pr.CI.State == ghclient.CIAwaitingApproval || pr.Mergeable == "UNKNOWN"
			switch {
			case moving:
				poll(pr.Ref(), nil)
			case strings.EqualFold(pr.AuthorLogin, s.set.Owner):
				// Mine, for a base that moves it into a conflict: snapshotted
				// only when its pull moved, unless its CI failed, as a rerun
				// turns it pending on the same head. A rerun that fails a
				// passed CI on the same head goes unseen until the pull moves,
				// as for others' PRs: the cost of not snapshotting every cycle.
				if pr.CI.State == ghclient.CIFailure {
					poll(pr.Ref(), nil)
				} else {
					poll(pr.Ref(), pr)
				}
			}
		}
		// An issue of mine whose recheck slot moved on.
		if is, ok := w.Last[k].(*ghclient.Issue); ok && is.Repo == repo && s.recheckSlot(is) != is.RecheckSlot {
			poll(is.Ref(), nil)
		}
	}
	return keys, polled, nil
}

// keepMergeable keeps a PR's last known mergeable while GitHub recomputes it
// (UNKNOWN) on the same head, as today: a conflict that flickers through UNKNOWN
// is one conflict, not two. A new head starts unknown.
func keepMergeable(snap, prev core.Snapshot) core.Snapshot {
	pr, ok := snap.(*ghclient.PR)
	if !ok || pr.Mergeable != "UNKNOWN" {
		return snap
	}
	old, ok := prev.(*ghclient.PR)
	if !ok || old.HeadSHA != pr.HeadSHA || old.Mergeable == "UNKNOWN" || old.Mergeable == "" {
		return snap
	}
	cp := *pr
	cp.Mergeable = old.Mergeable
	return &cp
}

// withRecheckSlot sets an issue's RecheckSlot as of now.
func (s *Source) withRecheckSlot(snap core.Snapshot) core.Snapshot {
	is, ok := snap.(*ghclient.Issue)
	if !ok {
		return snap
	}
	cp := *is
	cp.RecheckSlot = s.recheckSlot(is)
	return &cp
}

// recheckSlot is the issues.recheck_every period an open issue of mine is in
// now, or 0 for anyone else's or with no recheck_every. Each issue's periods
// start at their own offset, so my issues are not all rechecked at once.
func (s *Source) recheckSlot(is *ghclient.Issue) int64 {
	v, _ := policy.Lookup(s.values, "issues.recheck_every")
	every, _ := v.(time.Duration)
	if every <= 0 || is.State != "open" || !strings.EqualFold(is.AuthorLogin, s.set.Owner) {
		return 0
	}
	h := fnv.New64a()
	h.Write([]byte(is.Key().String()))
	offset := int64(h.Sum64() % uint64(every))
	return (s.clock.Now().UnixNano()+offset)/int64(every) + 1
}

// alert is a failed read as the core alerts it: github_auth when a token lacks a
// permission, which a person must fix, apart from passing failures.
func alert(what string, err error) error {
	kind := "github"
	if ghclient.IsForbidden(err) {
		kind = "github_auth"
	}
	return &adapter.Alert{Kind: kind, Err: fmt.Errorf("%s failed: %w", what, err)}
}
