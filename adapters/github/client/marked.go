package ghclient

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/adapters/github/markers"
)

// Kinds of Posted.
const (
	PostedReview        = "review"         // a PR review
	PostedIssueComment  = "issue_comment"  // an issue or PR conversation comment
	PostedReviewComment = "review_comment" // an inline comment or a thread reply
)

// Posted is a review or comment Jingles posted: mine, with a marker as its last line.
type Posted struct {
	Kind   string // one of the Posted* constants
	ID     int64
	NodeID string
	URL    string
	Marker markers.Marker
	// State and CommitID are a review's (APPROVED, COMMENTED, PENDING, ...; the
	// commit it is bound to). ReviewID is an inline comment's review.
	State    string
	CommitID string
	ReviewID int64
	// At is when it was created, or a review submitted; zero while pending.
	At time.Time
}

// FindMarked is the review, comment, or inline comment on the subject that I
// posted with m as its last line, or nil if there is none. It settles a create
// whose outcome is unknown. Reviews are searched first, since a review's inline
// comments carry the same marker as the review.
func (c *Client) FindMarked(ctx context.Context, kind core.SubjectKind, key Ref, m markers.Marker) (*Posted, error) {
	match := func(p []Posted) *Posted {
		for i := range p {
			if p[i].Marker == m {
				return &p[i]
			}
		}
		return nil
	}
	if kind == ghcore.KindPR {
		reviews, err := c.MarkedReviews(ctx, key)
		if err != nil {
			return nil, err
		}
		if p := match(reviews); p != nil {
			return p, nil
		}
	}
	comments, err := c.markedComments(ctx, key, "issues", PostedIssueComment)
	if err != nil {
		return nil, err
	}
	if p := match(comments); p != nil {
		return p, nil
	}
	if kind != ghcore.KindPR {
		return nil, nil
	}
	inline, err := c.markedComments(ctx, key, "pulls", PostedReviewComment)
	if err != nil {
		return nil, err
	}
	return match(inline), nil
}

// MarkedReviews is every review on the PR that Jingles posted, pending ones too,
// in GitHub's order (oldest first). The cutover reads the last reviewed head from
// the newest one's sha= and Jingles' approvals from those APPROVED.
func (c *Client) MarkedReviews(ctx context.Context, key Ref) ([]Posted, error) {
	path := fmt.Sprintf("/repos/%s/pulls/%d/reviews?per_page=100", key.Repo, key.Number)
	reviews, err := GetAll[review](ctx, c, c.snapToken, path, "")
	if err != nil {
		return nil, err
	}
	var out []Posted
	for _, r := range reviews {
		m, ok := c.marker(r.User, r.Body)
		if !ok {
			continue
		}
		p := Posted{Kind: PostedReview, ID: r.ID, NodeID: r.NodeID, URL: r.HTMLURL, Marker: m, State: r.State, CommitID: r.CommitID}
		if r.SubmittedAt != nil {
			p.At = r.SubmittedAt.UTC()
		}
		out = append(out, p)
	}
	return out, nil
}

// markedComments is the subject's comments of one endpoint ("issues" for the
// conversation, "pulls" for inline ones) that Jingles posted.
func (c *Client) markedComments(ctx context.Context, key Ref, where, kind string) ([]Posted, error) {
	path := fmt.Sprintf("/repos/%s/%s/%d/comments?per_page=100", key.Repo, where, key.Number)
	comments, err := GetAll[comment](ctx, c, c.snapToken, path, "")
	if err != nil {
		return nil, err
	}
	var out []Posted
	for _, cm := range comments {
		if m, ok := c.marker(cm.User, cm.Body); ok {
			out = append(out, Posted{Kind: kind, ID: cm.ID, NodeID: cm.NodeID, URL: cm.HTMLURL, Marker: m, ReviewID: cm.ReviewID, At: cm.Created.UTC()})
		}
	}
	return out, nil
}

// Thread is a review thread Jingles started: its first comment is mine and it, or
// its review, ends with a marker (policy's marked()).
type Thread struct {
	ID         string // the thread's node id
	IsResolved bool
	Path       string
	CommentID  int64 // the first comment's database id, which replies go to
	Marker     markers.Marker
}

const threadsQuery = `
query($owner: String!, $name: String!, $number: Int!, $cursor: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id isResolved path
          comments(first: 1) {
            nodes { databaseId author { login } body pullRequestReview { body } }
          }
        }
      }
    }
  }
}`

// MarkedThreads is every review thread on the PR that Jingles started, through
// GraphQL since REST has no resolved state.
func (c *Client) MarkedThreads(ctx context.Context, key Ref) ([]Thread, error) {
	owner, name, _ := strings.Cut(key.Repo, "/")
	vars := map[string]any{"owner": owner, "name": name, "number": key.Number}
	type node struct {
		ID         string `json:"id"`
		IsResolved bool   `json:"isResolved"`
		Path       string `json:"path"`
		Comments   struct {
			Nodes []struct {
				DatabaseID int64  `json:"databaseId"`
				Author     *user  `json:"author"`
				Body       string `json:"body"`
				Review     *struct {
					Body string `json:"body"`
				} `json:"pullRequestReview"`
			} `json:"nodes"`
		} `json:"comments"`
	}
	var out []Thread
	err := c.QueryPages(ctx, c.snapToken, threadsQuery, vars, []string{"repository", "pullRequest", "reviewThreads"}, func(raw json.RawMessage) error {
		var nodes []node
		if err := json.Unmarshal(raw, &nodes); err != nil {
			return err
		}
		for _, t := range nodes {
			if len(t.Comments.Nodes) == 0 {
				continue
			}
			first := t.Comments.Nodes[0]
			m, ok := c.marker(first.Author, first.Body)
			if !ok && first.Review != nil {
				m, ok = c.marker(first.Author, first.Review.Body)
			}
			if ok {
				out = append(out, Thread{ID: t.ID, IsResolved: t.IsResolved, Path: t.Path, CommentID: first.DatabaseID, Marker: m})
			}
		}
		return nil
	})
	return out, err
}
