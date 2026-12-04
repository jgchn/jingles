package github

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

// Listing is one cycle's look at a repo's open subjects of one kind.
type Listing struct {
	Open []core.SubjectKey // every open subject, most recently updated first
	// Changed are the subjects to snapshot again: listed for the first time since
	// the client started, updated or pushed since the last listing, or no longer
	// open (closed or merged).
	Changed []core.SubjectKey
	// NotModified: every page was a 304, so the listing cost no rate limit.
	NotModified bool
}

type listEntry struct {
	updated time.Time
	head    string
}

// ListPRs lists the repo's open PRs, ETag-cached page by page.
func (c *Client) ListPRs(ctx context.Context, repo string) (*Listing, error) {
	return c.list(ctx, core.KindPR, repo, "/repos/"+repo+"/pulls?state=open&sort=updated&direction=desc&per_page=100")
}

// ListIssues lists the repo's open issues (not PRs), ETag-cached page by page.
func (c *Client) ListIssues(ctx context.Context, repo string) (*Listing, error) {
	return c.list(ctx, core.KindIssue, repo, "/repos/"+repo+"/issues?state=open&sort=updated&direction=desc&per_page=100")
}

func (c *Client) list(ctx context.Context, kind core.SubjectKind, repo, path string) (*Listing, error) {
	if !core.ValidRepo(repo) {
		return nil, fmt.Errorf("github: bad repo %q", repo)
	}
	type item struct {
		Number    int       `json:"number"`
		UpdatedAt time.Time `json:"updated_at"`
		Head      struct {
			SHA string `json:"sha"`
		} `json:"head"`
		PullRequest json.RawMessage `json:"pull_request"`
	}
	now := map[int]listEntry{}
	out := &Listing{}
	allCached, err := c.pages(ctx, c.snapToken, path, func(body []byte) error {
		var items []item
		if err := json.Unmarshal(body, &items); err != nil {
			return err
		}
		for _, it := range items {
			// The issues endpoint lists PRs too.
			if kind == core.KindIssue && it.PullRequest != nil {
				continue
			}
			if _, dup := now[it.Number]; dup {
				continue // moved between pages while we read them
			}
			now[it.Number] = listEntry{updated: it.UpdatedAt, head: it.Head.SHA}
			out.Open = append(out.Open, core.SubjectKey{Repo: repo, Number: it.Number})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out.NotModified = allCached

	c.mu.Lock()
	defer c.mu.Unlock()
	stateKey := string(kind) + " " + repo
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
		out.Changed = append(out.Changed, core.SubjectKey{Repo: repo, Number: n})
	}
	c.listed[stateKey] = now
	return out, nil
}

// Recheck makes the next listing report key as changed again, whether it is still
// open or not. The engine calls it when a subject's snapshot failed, since the
// listing already counted that change as seen.
func (c *Client) Recheck(kind core.SubjectKind, key core.SubjectKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	stateKey := string(kind) + " " + key.Repo
	if c.listed[stateKey] == nil {
		c.listed[stateKey] = map[int]listEntry{}
	}
	// A zero entry differs from any listed one, and is gone if it is not listed.
	c.listed[stateKey][key.Number] = listEntry{}
}
