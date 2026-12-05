package review

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
)

// Drafts and feedback are records of the connection (adapter.Records): each
// draft in DraftsCollection by its id, the last id given in CountersCollection,
// and feedback in adapter.FeedbackCollection, where the core reads it back for
// the agent's next runs. Drafts are looked up by status and by review id
// through FindRecords; every change to one is a compare-and-swap on its
// revision.
const (
	DraftsCollection   = "review_drafts"
	CountersCollection = "counters" // id DraftsCollection: the last draft id
)

// DraftStatus is where a review on its way to GitHub is.
type DraftStatus string

const (
	DraftSending    DraftStatus = "sending"    // claimed and being sent; a crash leaves it to be settled by marker
	DraftWaiting    DraftStatus = "waiting"    // manual: my own pending review is in the way; retried each cycle
	DraftPending    DraftStatus = "pending"    // manual: my pending review on GitHub, followed by review id
	DraftPosted     DraftStatus = "posted"     // submitted, by the post itself or by me
	DraftRejected   DraftStatus = "rejected"   // GitHub refused the review (400, 422)
	DraftFailed     DraftStatus = "failed"     // did not land; the agent was told
	DraftDiscarded  DraftStatus = "discarded"  // I deleted the pending review, or the PR closed
	DraftSuperseded DraftStatus = "superseded" // a newer agent review replaced its pending review
)

// Draft is one review handed to review delivery, as its record holds it.
type Draft struct {
	ID       int64           `json:"id"`
	RunID    int64           `json:"run_id"`
	Agent    string          `json:"agent"`
	Subject  core.SubjectKey `json:"subject"`
	CommitID string          `json:"commit_id"`
	Event    string          `json:"event"` // "" for a pending review
	Body     string          `json:"body"`  // as sent: stripped and marked
	Comments json.RawMessage `json:"comments"`
	Mode     string          `json:"mode"` // manual or auto
	Status   DraftStatus     `json:"status"`
	ReviewID int64           `json:"review_id"` // GitHub's review id, once there is one
	Marker   string          `json:"marker"`
	Error    string          `json:"error"` // why it was rejected, failed, or discarded
	Created  time.Time       `json:"created"`
	Updated  time.Time       `json:"updated"`

	revision int64 // its record's
}

// Feedback is one signal from my edits to an agent's pending review, as its
// record holds it.
type Feedback struct {
	adapter.Feedback
	DraftID int64 `json:"draft_id"`
}

func draftOf(r adapter.Record) (*Draft, error) {
	var dr Draft
	if err := json.Unmarshal(r.Value, &dr); err != nil {
		return nil, fmt.Errorf("review draft %s: %w", r.ID, err)
	}
	dr.revision = r.Revision
	return &dr, nil
}

func (dr *Draft) record() (adapter.Record, error) {
	b, err := json.Marshal(dr)
	return adapter.Record{Collection: DraftsCollection, ID: strconv.FormatInt(dr.ID, 10), Value: b, Revision: dr.revision}, err
}

// createDraft stores dr under the connection's next draft id, which it sets.
func (d *Delivery) createDraft(ctx context.Context, dr *Draft) error {
	if dr.Comments == nil {
		dr.Comments = json.RawMessage("[]")
	}
	id, err := d.nextID(ctx)
	if err != nil {
		return err
	}
	dr.ID, dr.revision = id, 0
	r, err := dr.record()
	if err != nil {
		return err
	}
	r, err = d.Host.PutRecord(ctx, r)
	dr.revision = r.Revision
	return err
}

// nextID takes the next draft id from the counter, retrying when another
// delivery took one meanwhile.
func (d *Delivery) nextID(ctx context.Context) (int64, error) {
	for {
		r, err := d.Host.GetRecord(ctx, CountersCollection, DraftsCollection)
		var last int64
		switch {
		case errors.Is(err, adapter.ErrNotFound):
			r = adapter.Record{Collection: CountersCollection, ID: DraftsCollection}
		case err != nil:
			return 0, err
		default:
			if err := json.Unmarshal(r.Value, &last); err != nil {
				return 0, fmt.Errorf("the draft counter: %w", err)
			}
		}
		r.Value = json.RawMessage(strconv.FormatInt(last+1, 10))
		if _, err := d.Host.PutRecord(ctx, r); !errors.Is(err, adapter.ErrConflict) {
			return last + 1, err
		}
	}
}

// drafts are the drafts in any of statuses, oldest first.
func (d *Delivery) drafts(ctx context.Context, statuses ...DraftStatus) ([]*Draft, error) {
	var out []*Draft
	for _, st := range statuses {
		recs, err := d.Host.FindRecords(ctx, DraftsCollection, "status", string(st))
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			dr, err := draftOf(r)
			if err != nil {
				return nil, err
			}
			out = append(out, dr)
		}
	}
	slices.SortFunc(out, func(a, b *Draft) int { return int(a.ID - b.ID) })
	return out, nil
}

// draftByReviewID is the draft GitHub's review id belongs to, the newest if
// several adopted it; adapter.ErrNotFound when none did.
func (d *Delivery) draftByReviewID(ctx context.Context, reviewID int64) (*Draft, error) {
	if reviewID == 0 {
		return nil, adapter.ErrNotFound
	}
	recs, err := d.Host.FindRecords(ctx, DraftsCollection, "review_id", reviewID)
	if err != nil {
		return nil, err
	}
	var newest *Draft
	for _, r := range recs {
		dr, err := draftOf(r)
		if err != nil {
			return nil, err
		}
		if newest == nil || dr.ID > newest.ID {
			newest = dr
		}
	}
	if newest == nil {
		return nil, adapter.ErrNotFound
	}
	return newest, nil
}

// update writes next if its draft's record is still at next's revision, and
// reports whether it did, so api-proxy and the engine never both move one
// draft.
func (d *Delivery) update(ctx context.Context, next *Draft) (bool, error) {
	r, err := next.record()
	if err != nil {
		return false, err
	}
	r, err = d.Host.PutRecord(ctx, r)
	switch {
	case errors.Is(err, adapter.ErrConflict):
		return false, nil
	case err != nil:
		return false, err
	}
	next.revision = r.Revision
	return true, nil
}

// addFeedback stores the n-th feedback of dr.
func (d *Delivery) addFeedback(ctx context.Context, dr *Draft, n int, f core.Feedback) error {
	b, err := json.Marshal(Feedback{Feedback: adapter.Feedback{Agent: dr.Agent, RunID: dr.RunID, Feedback: f}, DraftID: dr.ID})
	if err != nil {
		return err
	}
	_, err = d.Host.PutRecord(ctx, adapter.Record{Collection: adapter.FeedbackCollection, ID: fmt.Sprintf("%d-%d", dr.ID, n), Value: b})
	return err
}
