package ghclient

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghcore"
)

// Listing is one cycle's look at a repo's open subjects of one kind (or, from
// ListClosed, its recently closed ones).
type Listing struct {
	Open []Ref // every subject listed, most recently updated first
	// Changed are the subjects to snapshot again: listed for the first time since
	// the client started (and not Seeded as they are), updated or pushed since the
	// last listing, or no longer open (closed or merged).
	Changed []Ref
	// NotModified: every page was a 304, so the listing cost no rate limit.
	NotModified bool
}

type listEntry struct {
	updated time.Time
	head    string
}

// ListPRs lists the repo's open PRs, ETag-cached page by page.
func (c *Client) ListPRs(ctx context.Context, repo string) (*Listing, error) {
	return c.list(ctx, ghcore.KindPR, repo, "/repos/"+repo+"/pulls?state=open&sort=updated&direction=desc&per_page=100", time.Time{})
}

// ListIssues lists the repo's open issues (not PRs), ETag-cached page by page.
func (c *Client) ListIssues(ctx context.Context, repo string) (*Listing, error) {
	return c.list(ctx, ghcore.KindIssue, repo, "/repos/"+repo+"/issues?state=open&sort=updated&direction=desc&per_page=100", time.Time{})
}

// ListClosed lists the repo's subjects of kind closed since the day of since;
// its Open are those closed ones. It reads those updated since that day, which
// includes every one closed since then, and leaves out those closed before it
// that an edit since touched. The day keeps the URL, and so its ETag, the same
// all day.
func (c *Client) ListClosed(ctx context.Context, kind core.SubjectKind, repo string, since time.Time) (*Listing, error) {
	day := since.UTC().Truncate(24 * time.Hour)
	return c.list(ctx, kind, repo, "/repos/"+repo+"/issues?state=closed&sort=updated&direction=desc&per_page=100&since="+day.Format(time.RFC3339), day)
}

// list lists path's subjects; a zero closedSince lists open ones, else those
// closed since it.
func (c *Client) list(ctx context.Context, kind core.SubjectKind, repo, path string, closedSince time.Time) (*Listing, error) {
	if !core.ValidRepo(repo) {
		return nil, fmt.Errorf("github: bad repo %q", repo)
	}
	type item struct {
		Number    int        `json:"number"`
		UpdatedAt time.Time  `json:"updated_at"`
		ClosedAt  *time.Time `json:"closed_at"`
		Head      struct {
			SHA string `json:"sha"`
		} `json:"head"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	now := map[int]listEntry{}
	out := &Listing{}
	fromIssues := strings.HasPrefix(path, "/repos/"+repo+"/issues?")
	allCached, err := c.pages(ctx, c.snapToken, path, func(body []byte) error {
		var items []item
		if err := json.Unmarshal(body, &items); err != nil {
			return err
		}
		for _, it := range items {
			// The issues endpoint lists PRs too; the pulls endpoint only PRs.
			if fromIssues && (it.PullRequest != nil) != (kind == ghcore.KindPR) {
				continue
			}
			if !closedSince.IsZero() && it.ClosedAt != nil && it.ClosedAt.Before(closedSince) {
				continue
			}
			if _, dup := now[it.Number]; dup {
				continue // moved between pages while we read them
			}
			now[it.Number] = listEntry{updated: it.UpdatedAt, head: it.Head.SHA}
			out.Open = append(out.Open, Ref{Repo: repo, Number: it.Number})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out.NotModified = allCached

	state := "open"
	if !closedSince.IsZero() {
		state = "closed"
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	stateKey := string(kind) + " " + state + " " + repo
	prev := c.listed[stateKey]
	for _, k := range out.Open {
		if p, ok := prev[k.Number]; !ok || !p.updated.Equal(now[k.Number].updated) || p.head != now[k.Number].head {
			out.Changed = append(out.Changed, k)
		}
	}
	var gone []int
	for n := range prev {
		if _, ok := now[n]; !ok {
			gone = append(gone, n)
		}
	}
	slices.Sort(gone)
	for _, n := range gone {
		out.Changed = append(out.Changed, Ref{Repo: repo, Number: n})
	}
	c.listed[stateKey] = now
	return out, nil
}

// Seed tells a fresh client the snapshots the core stored, so its first
// listings after a reopen or restart report only what moved since: a subject
// its listings have not reported yet counts as listed as its snapshot has it.
func (c *Client) Seed(stored map[core.SubjectKey]core.Snapshot) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, snap := range stored {
		var ref Ref
		var e listEntry
		switch s := snap.(type) {
		case *PR:
			ref, e = s.Ref(), listEntry{updated: s.UpdatedAt, head: s.HeadSHA}
		case *Issue:
			ref, e = s.Ref(), listEntry{updated: s.UpdatedAt}
		default:
			continue
		}
		state := "open"
		if !snap.Open() {
			state, e.head = "closed", "" // ListClosed reads the issues endpoint, which has no head
		}
		stateKey := string(snap.Key().Kind) + " " + state + " " + ref.Repo
		if c.listed[stateKey] == nil {
			c.listed[stateKey] = map[int]listEntry{}
		}
		if _, ok := c.listed[stateKey][ref.Number]; !ok {
			c.listed[stateKey][ref.Number] = e
		}
	}
}

// Recheck makes the next listing report key as changed again, whether it is still
// open or not. The engine calls it when a subject's snapshot failed, since the
// listing already counted that change as seen.
func (c *Client) Recheck(kind core.SubjectKind, key Ref) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, state := range []string{"open", "closed"} {
		stateKey := string(kind) + " " + state + " " + key.Repo
		if c.listed[stateKey] == nil {
			c.listed[stateKey] = map[int]listEntry{}
		}
		// A zero entry differs from any listed one, and is gone if it is not listed.
		c.listed[stateKey][key.Number] = listEntry{}
	}
}
