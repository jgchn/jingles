package review

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/adapters/github/markers"
)

func TestAutoPostsTheReviewAsSent(t *testing.T) {
	for _, event := range []string{"COMMENT", "APPROVE"} {
		t.Run(event, func(t *testing.T) {
			e := newEnv(t)
			resp, m, err := e.deliver(t, ghadapter.ModeAuto, event, "Body.", comment("a.go", 3, "Off by one."))
			if err != nil || resp.Status != http.StatusOK {
				t.Fatalf("Deliver = %+v, %v", resp, err)
			}
			sent := e.hub.payloads[0]
			if sent["event"] != event || sent["commit_id"] != sha || sent["body"] != "Body.\n\n"+m.String() {
				t.Errorf("sent %v", sent)
			}
			ds := e.drafts(t)
			if len(ds) != 1 || ds[0].Status != DraftPosted || ds[0].ReviewID != 1 || ds[0].Event != event {
				t.Errorf("drafts = %+v", ds[0])
			}
			if e.hub.called("DELETE") != 0 || len(e.hub.pending()) != 0 {
				t.Error("auto mode touched a pending review")
			}
		})
	}
}

// Found on the cluster: after a switch to auto, the reviewer's next review hit
// the pending review its manual-mode run left, and GitHub refused it with 422.
func TestAutoReplacesAnAgentPendingReviewAndWaitsBehindMine(t *testing.T) {
	t.Run("an agent's pending review is replaced", func(t *testing.T) {
		e := newEnv(t)
		e.deliver(t, ghadapter.ModeManual, "", "First look.")
		old := e.drafts(t)[0]
		resp, _, err := e.deliver(t, ghadapter.ModeAuto, "COMMENT", "Second look.")
		if err != nil || resp.Status != http.StatusOK {
			t.Fatalf("Deliver = %+v, %v", resp, err)
		}
		if e.hub.called("DELETE /repos/"+repo+"/pulls/7/reviews/") != 1 || len(e.hub.pending()) != 0 {
			t.Errorf("calls %v, pending %v", e.hub.calls, e.hub.pending())
		}
		if got := e.draft(t, old.ID); got.Status != DraftSuperseded {
			t.Errorf("old draft = %s", got.Status)
		}
		if d := e.drafts(t)[1]; d.Status != DraftPosted {
			t.Errorf("new draft = %s", d.Status)
		}
	})
	t.Run("my own pending review is waited behind", func(t *testing.T) {
		e := newEnv(t)
		mine := e.hub.add(owner, "My notes so far.", "PENDING")
		resp, _, err := e.deliver(t, ghadapter.ModeAuto, "COMMENT", "Body.")
		if err != nil || resp.Status != http.StatusAccepted {
			t.Fatalf("Deliver = %+v, %v", resp, err)
		}
		d := e.drafts(t)[0]
		if d.Status != DraftWaiting || e.hub.called("DELETE") != 0 {
			t.Fatalf("draft = %s, calls %v", d.Status, e.hub.calls)
		}
		mine.State = "COMMENTED" // I submit mine; the next cycle posts the review
		e.tick(t)
		if got := e.draft(t, d.ID); got.Status != DraftPosted || mine.Body != "My notes so far." {
			t.Errorf("after I submitted mine: %+v", got)
		}
	})
}

func TestManualCreatesMyPendingReview(t *testing.T) {
	e := newEnv(t)
	resp, m, err := e.deliver(t, ghadapter.ModeManual, "COMMENT", "Body.", comment("a.go", 3, "Off by one."))
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("Deliver = %+v, %v", resp, err)
	}
	if _, has := e.hub.payloads[0]["event"]; has {
		t.Errorf("a pending review was sent an event: %v", e.hub.payloads[0])
	}
	pending := e.hub.pending()
	if len(pending) != 1 || pending[0].Body != "Body.\n\n"+m.String() || len(pending[0].Comments) != 1 {
		t.Fatalf("pending = %+v", pending)
	}
	d := e.drafts(t)[0]
	if d.Status != DraftPending || d.ReviewID != pending[0].ID || d.Event != "" {
		t.Errorf("draft = %+v", d)
	}
	e.tick(t) // still pending on GitHub: nothing changes
	if d := e.draft(t, d.ID); d.Status != DraftPending {
		t.Errorf("after a tick: %s", d.Status)
	}
}

func TestMyOwnPendingReviewIsNeverTouched(t *testing.T) {
	e := newEnv(t)
	mine := e.hub.add(owner, "My notes so far.", "PENDING")
	resp, _, err := e.deliver(t, ghadapter.ModeManual, "", "Body.")
	if err != nil || resp.Status != http.StatusAccepted || !strings.Contains(string(resp.Body), "my own pending review") {
		t.Fatalf("Deliver = %+v, %v", resp, err)
	}
	d := e.drafts(t)[0]
	if d.Status != DraftWaiting {
		t.Fatalf("draft = %s", d.Status)
	}
	e.tick(t) // next cycle: still in my way
	if got := e.draft(t, d.ID); got.Status != DraftWaiting || e.hub.called("DELETE") != 0 || len(e.hub.payloads) != 0 {
		t.Fatalf("after a tick: %s, calls %v", got.Status, e.hub.calls)
	}
	mine.State = "COMMENTED" // I submit mine; the next cycle puts the draft up
	e.tick(t)
	got := e.draft(t, d.ID)
	if p := e.hub.pending(); got.Status != DraftPending || len(p) != 1 || got.ReviewID != p[0].ID {
		t.Errorf("after I submitted mine: %+v, pending %v", got, p)
	}
	if mine.Body != "My notes so far." || e.hub.called("DELETE") != 0 {
		t.Error("my own review was touched")
	}
}

func TestAnOlderAgentPendingReviewIsReplaced(t *testing.T) {
	for _, tc := range []struct {
		name   string
		edit   bool // I edited its body, marker and all; its stored id still says it is an agent's
		orphan bool // marked, but no draft knows it (an earlier engine's)
	}{{name: "by marker"}, {name: "by review id", edit: true}, {name: "orphan", orphan: true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			var old *Draft
			if tc.orphan {
				e.hub.add(owner, "x\n\n"+markers.Marker{Agent: "pr-reviewer", Run: 99, Call: 1}.String(), "PENDING")
			} else {
				e.deliver(t, ghadapter.ModeManual, "", "First look.")
				old = e.drafts(t)[0]
				if tc.edit {
					e.hub.pending()[0].Body = "My edits."
				}
			}
			before := e.hub.pending()[0].ID
			resp, _, err := e.deliver(t, ghadapter.ModeManual, "", "Second look.")
			if err != nil || resp.Status != http.StatusOK {
				t.Fatalf("Deliver = %+v, %v", resp, err)
			}
			if e.hub.called("DELETE /repos/"+repo+"/pulls/7/reviews/") != 1 {
				t.Errorf("calls %v", e.hub.calls)
			}
			p := e.hub.pending()
			if len(p) != 1 || p[0].ID == before || !strings.HasPrefix(p[0].Body, "Second look.") {
				t.Errorf("pending = %+v", p)
			}
			if old != nil {
				if got := e.draft(t, old.ID); got.Status != DraftSuperseded {
					t.Errorf("old draft = %s", got.Status)
				}
			}
		})
	}
}

func TestRefusedReviewIsReportedAndAlertedOnce(t *testing.T) {
	for _, mode := range []ghadapter.Mode{ghadapter.ModeAuto, ghadapter.ModeManual} {
		t.Run(string(mode), func(t *testing.T) {
			e := newEnv(t)
			e.hub.onCreate = []string{createRefuse}
			_, _, err := e.deliver(t, mode, "COMMENT", "Body.", comment("a.go", 999, "Off by one."))
			var re *ghapi.RefusalError
			if !errors.As(err, &re) || re.Status != http.StatusForbidden || !strings.Contains(re.Reason, "Line could not be resolved") {
				t.Fatalf("Deliver error = %v", err)
			}
			d := e.drafts(t)[0]
			if d.Status != DraftRejected || !strings.Contains(d.Error, "Line could not be resolved") {
				t.Errorf("draft = %+v", d)
			}
			e.tick(t) // not live any more: never retried
			if len(e.hub.payloads) != 1 || len(e.host.Alerts()) != 1 || !strings.HasPrefix(e.host.Alerts()[0], AlertRefused+": ") {
				t.Errorf("payloads %d, alerts %v", len(e.hub.payloads), e.host.Alerts())
			}
		})
	}
}

// Found on the cluster: one comment on a path outside the PR's diff made GitHub
// refuse the whole review with "Path could not be resolved", and the valid
// comment went with it.
func TestCommentsOutsideTheDiffMoveIntoTheBody(t *testing.T) {
	for _, mode := range []ghadapter.Mode{ghadapter.ModeAuto, ghadapter.ModeManual} {
		t.Run(string(mode), func(t *testing.T) {
			e := newEnv(t)
			ranged := comment("README.md", 56, "Keep the go-vet line.")
			ranged["start_line"] = int64(55)
			resp, m, err := e.deliver(t, mode, "COMMENT", "Body.", comment("a.go", 3, "Off by one."), ranged)
			if err != nil || resp.Status != http.StatusOK {
				t.Fatalf("Deliver = %+v, %v", resp, err)
			}
			sent := e.hub.payloads[0]
			want := "Body.\n\nOn `README.md` lines 55-56, outside this PR's diff:\n\nKeep the go-vet line.\n\n" + m.String()
			if sent["body"] != want {
				t.Errorf("body = %q", sent["body"])
			}
			cs := sent["comments"].([]any)
			if len(cs) != 1 || cs[0].(map[string]any)["path"] != "a.go" {
				t.Errorf("comments = %v", cs)
			}
			var stored []inline
			if err := json.Unmarshal(e.drafts(t)[0].Comments, &stored); err != nil || len(stored) != 1 {
				t.Errorf("stored comments = %+v, %v", stored, err)
			}
		})
	}
}

func TestCommentsGoAsSentWhenTheFilesCannotBeListed(t *testing.T) {
	e := newEnv(t)
	e.hub.filesFail = true
	resp, _, err := e.deliver(t, ghadapter.ModeAuto, "COMMENT", "Body.", comment("a.go", 3, "Off by one."))
	if err != nil || resp.Status != http.StatusOK {
		t.Fatalf("Deliver = %+v, %v", resp, err)
	}
	if cs := e.hub.payloads[0]["comments"].([]any); len(cs) != 1 {
		t.Errorf("comments = %v", cs)
	}
}

func TestUnknownOutcomeIsSettledByMarker(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    ghadapter.Mode
		how     string
		status  int // the agent's answer, 0 for an error
		draft   DraftStatus
		reviews int
	}{
		{"auto landed then 502", ghadapter.ModeAuto, createLand502, http.StatusCreated, DraftPosted, 1},
		{"auto landed then dropped", ghadapter.ModeAuto, createDrop, http.StatusCreated, DraftPosted, 1},
		{"auto lost", ghadapter.ModeAuto, createLost502, 0, DraftFailed, 0},
		{"manual landed then dropped", ghadapter.ModeManual, createDrop, http.StatusCreated, DraftPending, 1},
		{"manual lost", ghadapter.ModeManual, createLost502, 0, DraftFailed, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.hub.onCreate = []string{tc.how}
			resp, m, err := e.deliver(t, tc.mode, "COMMENT", "Body.")
			if tc.status == 0 {
				if err == nil || !strings.Contains(err.Error(), "did not land") {
					t.Fatalf("Deliver = %+v, %v", resp, err)
				}
			} else {
				var got ghReview
				_ = json.Unmarshal(resp.Body, &got)
				if err != nil || resp.Status != tc.status || got.ID != 1 || !strings.HasSuffix(got.Body, m.String()) {
					t.Fatalf("Deliver = %+v (%s), %v", resp, resp.Body, err)
				}
			}
			if d := e.drafts(t)[0]; d.Status != tc.draft || len(e.hub.reviews) != tc.reviews || len(e.hub.payloads) != 1 {
				t.Errorf("draft %s, reviews %d, creates %d", d.Status, len(e.hub.reviews), len(e.hub.payloads))
			}
		})
	}
}

func TestUnknownOutcomeThatCannotBeLookedUpIsSettledLater(t *testing.T) {
	e := newEnv(t)
	e.hub.onCreate = []string{createLand502}
	e.hub.listFails = true
	resp, _, err := e.deliver(t, ghadapter.ModeAuto, "COMMENT", "Body.")
	if err != nil || resp.Status != http.StatusBadGateway {
		t.Fatalf("Deliver = %+v, %v", resp, err)
	}
	d := e.drafts(t)[0]
	if d.Status != DraftSending {
		t.Fatalf("draft = %s", d.Status)
	}
	e.hub.listFails = false
	e.tick(t) // too soon: it may still be in flight
	if got := e.draft(t, d.ID); got.Status != DraftSending {
		t.Fatalf("settled too soon: %s", got.Status)
	}
	e.clock.Advance(SettleAfter)
	e.tick(t)
	if got := e.draft(t, d.ID); got.Status != DraftPosted || got.ReviewID != 1 {
		t.Errorf("after settling: %+v", got)
	}
	if a := e.audit(t, 1); a.Outcome != core.AuditOK || a.ResponseID != "1" {
		t.Errorf("audit = %+v", a)
	}
	if len(e.hub.payloads) != 1 {
		t.Errorf("posted %d times", len(e.hub.payloads))
	}
}

func TestReconcileAfterACrashBetweenSendAndRecord(t *testing.T) {
	e := newEnv(t)
	var ids []int64
	for _, body := range []string{"Sent.", "Unsent.", "Recent."} {
		e.deliver(t, ghadapter.ModeAuto, "COMMENT", body)
		d := e.drafts(t)[len(ids)]
		// Back to sending, as a crash before recording would leave it.
		d.Status = DraftSending
		if body != "Recent." {
			d.Updated = t0.Add(-SettleAfter)
		}
		if ok, err := e.d.update(ctx, d); !ok || err != nil {
			t.Fatal(ok, err)
		}
		if body == "Unsent." {
			e.hub.reviews = removeReview(e.hub.reviews, d.ReviewID)
		}
		ids = append(ids, d.ID)
	}
	if err := e.d.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	want := []DraftStatus{DraftPosted, DraftFailed, DraftSending}
	outcomes := []core.AuditOutcome{core.AuditOK, core.AuditFailed, core.AuditPending}
	for i, id := range ids {
		if got := e.draft(t, id); got.Status != want[i] {
			t.Errorf("draft %d = %s, want %s", i, got.Status, want[i])
		}
		if a := e.audit(t, i+1); a.Outcome != outcomes[i] {
			t.Errorf("audit %d = %s, want %s", i, a.Outcome, outcomes[i])
		}
	}
	if len(e.hub.payloads) != 3 {
		t.Errorf("reconcile posted again: %d creates", len(e.hub.payloads))
	}
}

func TestReconcileLeavesWhatGitHubCannotAnswer(t *testing.T) {
	e := newEnv(t)
	e.hub.onCreate = []string{createLand502}
	e.hub.listFails = true
	e.deliver(t, ghadapter.ModeAuto, "COMMENT", "Body.")
	e.clock.Advance(SettleAfter)
	if err := e.d.Reconcile(ctx); err == nil {
		t.Error("Reconcile hid that GitHub could not be asked")
	}
	if d := e.drafts(t)[0]; d.Status != DraftSending {
		t.Errorf("draft = %s", d.Status)
	}
}

func TestSubmittedPendingReviewIsPostedWithFeedback(t *testing.T) {
	e := newEnv(t)
	e.deliver(t, ghadapter.ModeManual, "", "Body.",
		comment("a.go", 3, "Off by one."), comment("b.go", 9, "Nit: rename."), comment("c.go", 1, "Missing test."))
	d := e.drafts(t)[0]
	rv := e.hub.pending()[0]
	e.tick(t)
	if got := e.draft(t, d.ID); got.Status != DraftPending {
		t.Fatalf("still pending on GitHub, but %s", got.Status)
	}
	// I delete b.go's, reword a.go's, keep c.go's, add my own, edit the body, and submit.
	third := rv.Comments[2]
	rv.Comments = []map[string]any{
		{"path": "a.go", "line": 3, "body": "Also here."},
		third,
		{"path": "a.go", "line": nil, "original_line": 3, "body": "Off by two?"},
	}
	rv.Body, rv.State = "Reworded, no marker.", "COMMENTED"
	e.tick(t)
	if got := e.draft(t, d.ID); got.Status != DraftPosted {
		t.Fatalf("draft = %s", got.Status)
	}
	fb := e.feedback(t)
	got := map[string]string{}
	for _, f := range fb {
		got[f.Path] = f.Signal
		if f.DraftID != d.ID || f.RunID != e.run.ID || strings.Contains(f.Finding, "<!--") {
			t.Errorf("feedback %+v", f)
		}
	}
	if len(fb) != 2 || got["b.go"] != "bad" || got["a.go"] != "edited" {
		t.Errorf("feedback = %v", got)
	}
	e.tick(t) // posted is final: no feedback twice
	if again := e.feedback(t); len(again) != 2 {
		t.Errorf("feedback twice: %d", len(again))
	}
}

func TestDeletedPendingReviewIsDiscarded(t *testing.T) {
	e := newEnv(t)
	e.deliver(t, ghadapter.ModeManual, "", "Body.", comment("a.go", 3, "Off by one."))
	e.hub.reviews = nil // I deleted it on GitHub
	e.tick(t)
	if d := e.drafts(t)[0]; d.Status != DraftDiscarded {
		t.Errorf("draft = %s", d.Status)
	}
	if fb := e.feedback(t); len(fb) != 0 {
		t.Errorf("feedback = %v", fb)
	}
}

func TestDraftsOfClosedPRsAreDiscarded(t *testing.T) {
	e := newEnv(t)
	e.hub.add(owner, "Mine.", "PENDING")
	e.deliver(t, ghadapter.ModeManual, "", "Body.")
	e.hub.prState = "closed"
	e.tick(t)
	if d := e.drafts(t)[0]; d.Status != DraftDiscarded || len(e.hub.payloads) != 0 {
		t.Errorf("draft = %s, creates %d", d.Status, len(e.hub.payloads))
	}
}

// The watch's stored snapshot says whether the PR is open; GitHub is asked only
// when there is none.
func TestTickReadsTheStoredSnapshot(t *testing.T) {
	e := newEnv(t)
	e.hub.add(owner, "Mine.", "PENDING")
	e.deliver(t, ghadapter.ModeManual, "", "Body.")
	e.host.AddSubject(&ghclient.PR{Origin: "github", Repo: repo, Number: 7, State: "open"})
	prReads := func() int {
		e.hub.mu.Lock()
		defer e.hub.mu.Unlock()
		return len(slices.DeleteFunc(slices.Clone(e.hub.calls), func(c string) bool { return c != "GET /repos/"+repo+"/pulls/7" }))
	}
	before := prReads()
	e.tick(t)
	if n := prReads() - before; n != 0 {
		t.Errorf("read the PR %d times", n)
	}
	e.host.AddSubject(&ghclient.PR{Origin: "github", Repo: repo, Number: 7, State: "closed"})
	e.tick(t)
	if d := e.drafts(t)[0]; d.Status != DraftDiscarded {
		t.Errorf("draft = %s", d.Status)
	}
}

func TestApprovingAnExistingReviewIsForwarded(t *testing.T) {
	e := newEnv(t)
	rv := e.hub.add(owner, "", "PENDING")
	m := markers.Marker{Agent: "pr-reviewer", Run: e.run.ID, Call: 1, SHA: sha}
	req := &ghapi.Request{Action: "pr.approve", Method: http.MethodPost, Path: reviewsPath(ghclient.RefOf(key)) + "/1/events",
		Repo: repo, Number: 7, Body: map[string]any{"event": "APPROVE", "body": markers.WithMarker("LGTM", m)}}
	resp, err := e.d.Deliver(ctx, ghapi.Delivery{Run: e.run, Mode: ghadapter.ModeAuto, Request: req, Marker: m})
	if err != nil || resp.Status != http.StatusOK || rv.State != "APPROVED" {
		t.Fatalf("Deliver = %+v, %v; state %s", resp, err, rv.State)
	}
	if len(e.drafts(t)) != 0 {
		t.Error("a submit made a draft")
	}
	_, err = e.d.Deliver(ctx, ghapi.Delivery{Run: e.run, Mode: ghadapter.ModeManual, Request: req, Marker: m})
	var re *ghapi.RefusalError
	if !errors.As(err, &re) || re.Status != http.StatusForbidden {
		t.Errorf("manual submit: %v", err)
	}
}

func TestFeedbackMatchesByPositionWithoutALine(t *testing.T) {
	n := func(i int) *int { return &i }
	sent := []inline{{Path: "a.go", Body: "x", Position: n(4)}, {Path: "a.go", Body: "y", Position: n(9)}}
	got := []inline{{Path: "a.go", Body: "x", Line: n(12), Position: n(4)}}
	fb := feedback(sent, got)
	if len(fb) != 1 || fb[0].Comment.Body != "y" || fb[0].Signal != signalBad {
		t.Errorf("feedback = %+v", fb)
	}
}
