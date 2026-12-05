package engine

import (
	"context"
	"strconv"
	"strings"

	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/policy"
)

// GitHub is what the engine still does on GitHub itself, beyond its Source.
//
// TODO(adapter split 3b): move into the GitHub adapter, and drop this interface:
// the first-sight baseline from marked reviews (lastMarkedHead), hold.ack's
// reactions (ack), the github.dismiss_stale_approvals end action
// (dismissStale), the mirror sync before a run (Deps.SyncMirror), review
// delivery's tick and reconcile (Deps.Reviews, as Upkeep), and ping delivery
// to a GitHub issue (the alert sink).
type GitHub interface {
	core.GitHub
	// MarkedReviews are the reviews Jingles posted on a PR, oldest first.
	MarkedReviews(ctx context.Context, key core.SubjectKey) ([]MarkedReview, error)
}

// MarkedReview is a review Jingles posted: mine, with a marker as its last line.
type MarkedReview struct {
	ID       int64
	State    string // APPROVED, COMMENTED, PENDING, ...
	CommitID string // the commit it is bound to
	Marker   policy.Marker
}

// ghRef is the repo and number of a GitHub subject key (owner/name#number); the
// zero values for any other key. TODO(adapter split 3b): goes with GitHub.
func ghRef(key core.SubjectKey) (repo string, number int) {
	repo, n, ok := strings.Cut(key.ID, "#")
	if !ok {
		return "", 0
	}
	number, _ = strconv.Atoi(n)
	return repo, number
}
