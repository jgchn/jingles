package review

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/adapters/github/markers"
)

// ghReview is the part of a GitHub review delivery reads.
type ghReview struct {
	ID       int64  `json:"id"`
	NodeID   string `json:"node_id,omitempty"`
	User     *user  `json:"user,omitempty"`
	Body     string `json:"body"`
	State    string `json:"state"`
	CommitID string `json:"commit_id,omitempty"`
	HTMLURL  string `json:"html_url,omitempty"`
}

type user struct {
	Login string `json:"login"`
}

// reviews lists the PR's reviews with the write token, which alone sees my
// pending one.
func (d *Delivery) reviews(ctx context.Context, k core.SubjectKey) ([]ghReview, error) {
	return ghclient.GetAll[ghReview](ctx, d.GitHub, ghcore.TokenWrite, reviewsPath(ghclient.RefOf(k))+"?per_page=100", "")
}

// prFiles is the set of paths in the PR's diff, the only ones an inline comment
// may name.
func (d *Delivery) prFiles(ctx context.Context, k core.SubjectKey) (map[string]bool, error) {
	ref := ghclient.RefOf(k)
	files, err := ghclient.GetAll[struct {
		Filename string `json:"filename"`
	}](ctx, d.GitHub, ghcore.TokenRead, fmt.Sprintf("/repos/%s/pulls/%d/files?per_page=100", ref.Repo, ref.Number), "")
	if err != nil {
		return nil, err
	}
	set := make(map[string]bool, len(files))
	for _, f := range files {
		set[f.Filename] = true
	}
	return set, nil
}

func (d *Delivery) mine(r *ghReview) bool {
	return r.User != nil && strings.EqualFold(r.User.Login, d.GitHub.Owner())
}

// myPending is my pending review on the PR; GitHub allows one.
func (d *Delivery) myPending(reviews []ghReview) *ghReview {
	for i := range reviews {
		if reviews[i].State == "PENDING" && d.mine(&reviews[i]) {
			return &reviews[i]
		}
	}
	return nil
}

// carries reports whether r ends with marker as its last line.
func (d *Delivery) carries(r *ghReview, marker string) bool {
	want, ok := markers.ParseMarker(marker)
	got, has := markers.TrailingMarker(r.Body)
	return ok && has && got == want
}

// agents reports whether a pending review of mine is an agent's: a draft
// adopted its id (I may have edited its marker away), or it ends with a marker.
func (d *Delivery) agents(ctx context.Context, r *ghReview) bool {
	if _, err := d.draftByReviewID(ctx, r.ID); err == nil {
		return true
	}
	_, ok := markers.TrailingMarker(r.Body)
	return ok
}

func (d *Delivery) deletePending(ctx context.Context, k core.SubjectKey, id int64) error {
	resp, err := d.GitHub.REST(ctx, ghcore.RESTRequest{
		Token: ghcore.TokenWrite, Method: http.MethodDelete, Path: fmt.Sprintf("%s/%d", reviewsPath(ghclient.RefOf(k)), id),
	})
	switch {
	case err != nil:
		return err
	case resp.Status/100 != 2 && resp.Status != http.StatusNotFound:
		return fmt.Errorf("GitHub answered HTTP %d: %s", resp.Status, githubMessage(resp.Body))
	}
	return nil
}

// findMine is my review on the PR that ends with dr's marker, or nil.
func (d *Delivery) findMine(ctx context.Context, dr *Draft) (*ghReview, error) {
	reviews, err := d.reviews(ctx, dr.Subject)
	if err != nil {
		return nil, err
	}
	for i := len(reviews) - 1; i >= 0; i-- {
		if d.mine(&reviews[i]) && d.carries(&reviews[i], dr.Marker) {
			return &reviews[i], nil
		}
	}
	return nil, nil
}

// inline is an inline review comment, as an agent sent it or GitHub lists it.
type inline struct {
	Path             string `json:"path"`
	Body             string `json:"body"`
	Line             *int   `json:"line,omitempty"`
	Position         *int   `json:"position,omitempty"`
	OriginalLine     *int   `json:"original_line,omitempty"`
	OriginalPosition *int   `json:"original_position,omitempty"`
}

// line and position fall back to the original ones, which GitHub keeps when a
// later push outdates the comment.
func (c inline) line() *int {
	if c.Line != nil {
		return c.Line
	}
	return c.OriginalLine
}

func (c inline) position() *int {
	if c.Position != nil {
		return c.Position
	}
	return c.OriginalPosition
}

// Signals of comment feedback (DESIGN 6.3).
const (
	signalBad    = "bad"    // I deleted the agent's comment before submitting
	signalEdited = "edited" // I changed its text
)

// signal is one signal about one comment the agent sent.
type signal struct {
	Comment inline
	Signal  string
}

// feedback is a signal for each sent comment I deleted or edited before
// submitting. Comments match by path and line, or position when the agent gave
// no line; a match with the same text wins over one without.
func feedback(sent, submitted []inline) []signal {
	left := append([]inline(nil), submitted...)
	var out []signal
	for _, c := range sent {
		match, same := -1, false
		for i, g := range left {
			if !sameSpot(c, g) {
				continue
			}
			if strings.TrimSpace(g.Body) == strings.TrimSpace(c.Body) {
				match, same = i, true
				break
			}
			if match < 0 {
				match = i
			}
		}
		if match < 0 {
			out = append(out, signal{c, signalBad})
			continue
		}
		left = append(left[:match], left[match+1:]...)
		if !same {
			out = append(out, signal{c, signalEdited})
		}
	}
	return out
}

func sameSpot(sent, got inline) bool {
	if sent.Path != got.Path {
		return false
	}
	if sent.Line != nil {
		return eq(got.line(), sent.Line)
	}
	return eq(got.position(), sent.position())
}

func eq(a, b *int) bool {
	return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
}
