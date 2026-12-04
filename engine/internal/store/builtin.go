package store

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

// Accessors the built-ins need: review delivery's drafts and the feedback its
// pending reviews collect.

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

// ReviewDraft is one review handed to review delivery.
type ReviewDraft struct {
	ID       int64
	RunID    int64
	Agent    string
	Subject  core.SubjectKey
	CommitID string
	Event    string // "" for a pending review
	Body     string // as sent: stripped and marked
	Comments json.RawMessage
	Mode     string // manual or auto
	Status   DraftStatus
	ReviewID int64 // GitHub's review id, once there is one
	Marker   string
	Error    string // why it was rejected, failed, or discarded
	Created  time.Time
	Updated  time.Time
}

const draftCols = `id, run_id, agent, repo, number, commit_id, event, body, comments, mode, status,
	review_id, marker, error, created_at, updated_at`

func scanDraft(row interface{ Scan(...any) error }) (*ReviewDraft, error) {
	var d ReviewDraft
	var comments, status string
	var created, updated int64
	err := row.Scan(&d.ID, &d.RunID, &d.Agent, &d.Subject.Repo, &d.Subject.Number, &d.CommitID, &d.Event,
		&d.Body, &comments, &d.Mode, &status, &d.ReviewID, &d.Marker, &d.Error, &created, &updated)
	if err != nil {
		return nil, notFound(err)
	}
	d.Comments, d.Status = json.RawMessage(comments), DraftStatus(status)
	d.Created, d.Updated = fromTS(created), fromTS(updated)
	return &d, nil
}

// CreateReviewDraft inserts d and sets its ID. Comments nil is stored as [].
func (s *Store) CreateReviewDraft(ctx context.Context, d *ReviewDraft) error {
	comments := string(d.Comments)
	if comments == "" {
		comments = "[]"
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO review_drafts (run_id, agent, repo, number, commit_id,
		event, body, comments, mode, status, review_id, marker, error, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		d.RunID, d.Agent, d.Subject.Repo, d.Subject.Number, d.CommitID, d.Event, d.Body, comments, d.Mode,
		string(d.Status), d.ReviewID, d.Marker, d.Error, ts(d.Created), ts(d.Updated))
	if err != nil {
		return err
	}
	d.ID, err = res.LastInsertId()
	return err
}

func (s *Store) GetReviewDraft(ctx context.Context, id int64) (*ReviewDraft, error) {
	return scanDraft(s.db.QueryRowContext(ctx, "SELECT "+draftCols+" FROM review_drafts WHERE id = ?", id))
}

// ReviewDraftByReviewID is the draft GitHub's review id belongs to, newest first
// if several adopted it.
func (s *Store) ReviewDraftByReviewID(ctx context.Context, reviewID int64) (*ReviewDraft, error) {
	if reviewID == 0 {
		return nil, ErrNotFound
	}
	return scanDraft(s.db.QueryRowContext(ctx, "SELECT "+draftCols+
		" FROM review_drafts WHERE review_id = ? ORDER BY id DESC LIMIT 1", reviewID))
}

// ReviewDrafts are the drafts in any of statuses, oldest first.
func (s *Store) ReviewDrafts(ctx context.Context, statuses ...DraftStatus) ([]*ReviewDraft, error) {
	if len(statuses) == 0 {
		return nil, nil
	}
	args := make([]any, len(statuses))
	for i, st := range statuses {
		args[i] = string(st)
	}
	marks := strings.TrimSuffix(strings.Repeat("?, ", len(statuses)), ", ")
	rows, err := s.db.QueryContext(ctx, "SELECT "+draftCols+" FROM review_drafts WHERE status IN ("+marks+") ORDER BY id", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ReviewDraft
	for rows.Next() {
		d, err := scanDraft(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// UpdateReviewDraft writes d's status, event, review id, error, and update time,
// but only while the stored status is still from. It reports whether it did, so
// api-proxy and the engine, in two processes, never both move one draft.
func (s *Store) UpdateReviewDraft(ctx context.Context, d *ReviewDraft, from DraftStatus) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE review_drafts SET status = ?, event = ?, review_id = ?,
		error = ?, updated_at = ? WHERE id = ? AND status = ?`,
		string(d.Status), d.Event, d.ReviewID, d.Error, ts(d.Updated), d.ID, string(from))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReviewFeedback is one signal from my edits to an agent's pending review.
type ReviewFeedback struct {
	ID      int64
	Agent   string
	RunID   int64
	DraftID int64
	Subject core.SubjectKey
	Path    string
	Line    int
	Finding string // the agent's comment, without its marker
	Signal  string // bad or edited
	Created time.Time
}

func (s *Store) AddReviewFeedback(ctx context.Context, f *ReviewFeedback) error {
	res, err := s.db.ExecContext(ctx, `INSERT INTO review_feedback (agent, run_id, draft_id, repo, number,
		path, line, finding, signal, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		f.Agent, f.RunID, f.DraftID, f.Subject.Repo, f.Subject.Number, f.Path, f.Line, f.Finding, f.Signal, ts(f.Created))
	if err != nil {
		return err
	}
	f.ID, err = res.LastInsertId()
	return err
}

// ReviewFeedbackFor is an agent's feedback created at or after since, newest
// first, for the context of its next run.
func (s *Store) ReviewFeedbackFor(ctx context.Context, agent string, since time.Time) ([]*ReviewFeedback, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, agent, run_id, draft_id, repo, number, path, line,
		finding, signal, created_at FROM review_feedback WHERE agent = ? AND created_at >= ?
		ORDER BY id DESC`, agent, ts(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ReviewFeedback
	for rows.Next() {
		var f ReviewFeedback
		var created int64
		if err := rows.Scan(&f.ID, &f.Agent, &f.RunID, &f.DraftID, &f.Subject.Repo, &f.Subject.Number,
			&f.Path, &f.Line, &f.Finding, &f.Signal, &created); err != nil {
			return nil, err
		}
		f.Created = fromTS(created)
		out = append(out, &f)
	}
	return out, rows.Err()
}
