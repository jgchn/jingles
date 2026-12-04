package store

import (
	"errors"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

func reviewerRun(t *testing.T, s *Store) *core.Run {
	t.Helper()
	r := &core.Run{Agent: "pr-reviewer", Kind: core.KindPR, Subject: pr, Trigger: "new_code",
		Status: core.RunRunning, CreatedAt: t0}
	if err := s.CreateRun(ctx, r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestReviewDrafts(t *testing.T) {
	s, _ := open(t)
	r := reviewerRun(t, s)
	d := &ReviewDraft{RunID: r.ID, Agent: r.Agent, Subject: pr, CommitID: "abc", Body: "Body.",
		Mode: "manual", Status: DraftSending, Marker: "<!-- m -->", Created: t0, Updated: t0}
	if err := s.CreateReviewDraft(ctx, d); err != nil || d.ID == 0 {
		t.Fatalf("create: id %d, %v", d.ID, err)
	}
	got, err := s.GetReviewDraft(ctx, d.ID)
	if err != nil || string(got.Comments) != "[]" || got.Status != DraftSending || got.Subject != pr || !got.Created.Equal(t0) {
		t.Fatalf("get = %+v, %v", got, err)
	}

	// Moves happen only from the status the caller saw.
	d.Status, d.ReviewID, d.Updated = DraftPending, 77, t0.Add(time.Minute)
	if ok, err := s.UpdateReviewDraft(ctx, d, DraftSending); !ok || err != nil {
		t.Fatalf("update from sending: %v, %v", ok, err)
	}
	d.Status = DraftPosted
	if ok, err := s.UpdateReviewDraft(ctx, d, DraftWaiting); ok || err != nil {
		t.Fatalf("update from a stale status: %v, %v", ok, err)
	}
	if got, err := s.ReviewDraftByReviewID(ctx, 77); err != nil || got.ID != d.ID || got.Status != DraftPending {
		t.Errorf("by review id = %+v, %v", got, err)
	}
	if _, err := s.ReviewDraftByReviewID(ctx, 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("review id 0: %v", err)
	}

	other := &ReviewDraft{RunID: r.ID, Agent: r.Agent, Subject: pr, CommitID: "abc", Mode: "manual",
		Status: DraftWaiting, Created: t0, Updated: t0}
	if err := s.CreateReviewDraft(ctx, other); err != nil {
		t.Fatal(err)
	}
	live, err := s.ReviewDrafts(ctx, DraftWaiting, DraftPending)
	if err != nil || len(live) != 2 || live[0].ID != d.ID || live[1].ID != other.ID {
		t.Errorf("live drafts = %v, %v", live, err)
	}
	if none, err := s.ReviewDrafts(ctx); none != nil || err != nil {
		t.Errorf("no statuses = %v, %v", none, err)
	}
}

func TestReviewFeedback(t *testing.T) {
	s, _ := open(t)
	r := reviewerRun(t, s)
	d := &ReviewDraft{RunID: r.ID, Agent: r.Agent, Subject: pr, Mode: "manual", Status: DraftPosted, Created: t0, Updated: t0}
	if err := s.CreateReviewDraft(ctx, d); err != nil {
		t.Fatal(err)
	}
	for i, sig := range []string{"bad", "edited"} {
		f := &ReviewFeedback{Agent: r.Agent, RunID: r.ID, DraftID: d.ID, Subject: pr, Path: "a.go", Line: 3,
			Finding: "Off by one.", Signal: sig, Created: t0.Add(time.Duration(i) * time.Hour)}
		if err := s.AddReviewFeedback(ctx, f); err != nil {
			t.Fatal(err)
		}
	}
	all, err := s.ReviewFeedbackFor(ctx, r.Agent, time.Time{})
	if err != nil || len(all) != 2 || all[0].Signal != "edited" || all[1].Path != "a.go" || all[1].Line != 3 {
		t.Errorf("feedback = %+v, %v", all, err)
	}
	recent, _ := s.ReviewFeedbackFor(ctx, r.Agent, t0.Add(time.Hour))
	if len(recent) != 1 || recent[0].Signal != "edited" {
		t.Errorf("since an hour = %+v", recent)
	}
	if other, _ := s.ReviewFeedbackFor(ctx, "pr-fixer", time.Time{}); len(other) != 0 {
		t.Errorf("another agent's = %+v", other)
	}
}
