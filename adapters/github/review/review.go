// Package review is the review-delivery built-in behind pr.review and pr.approve
// (DESIGN 4.6). api-proxy hands it a review that is
// already classified, bound, counted, scoped, and marked; it puts the review on
// GitHub with the write token the way the subject's posting mode says.
//
//   - auto: the review is posted as the agent sent it (COMMENT or APPROVE). An
//     unknown outcome is settled by looking for its marker, so it never goes twice.
//   - manual: the review becomes my pending review (no event), which only I see
//     until I submit it. GitHub allows one pending review per user per PR: an older
//     agent pending review is deleted and replaced, my own is never touched, and
//     the review waits as a draft that Tick retries.
//
// Each Tick also follows pending reviews by id (today's sync_drafts):
// submitted means posted, with feedback for agent comments I deleted or edited;
// gone means discarded.
package review

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/ghapi"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/adapters/github/markers"
)

// AlertRefused is the alert kind for a review GitHub refused.
const AlertRefused = "review_refused"

// SettleAfter is how long a draft may stay sending before Tick or Reconcile
// settles it by its marker. It is longer than one GitHub call can take, so a
// delivery still in flight in api-proxy is never settled under it.
const SettleAfter = 5 * time.Minute

// Delivery implements ghapi.ReviewDelivery. api-proxy calls Deliver; the engine
// calls Tick each cycle and Reconcile at startup. Both may run at once in two
// processes: every change to a draft is conditional on the revision it was read
// at. Each connection runs its own delivery over its own drafts, so only that
// connection's token posts them.
type Delivery struct {
	// Host is the connection's: its drafts and feedback, the run audit, the
	// stored snapshots, and alerts.
	Host adapter.Host
	// GitHub must hold the write token: pending reviews are visible only to me.
	GitHub *ghclient.Client
	Clock  core.Clock // nil means the system clock
	Log    *slog.Logger
}

var _ ghapi.ReviewDelivery = (*Delivery)(nil)

// Deliver puts one review on GitHub. A review that waits behind my own pending
// review answers 202 with a body saying so.
func (d *Delivery) Deliver(ctx context.Context, del ghapi.Delivery) (*ghcore.Response, error) {
	req := del.Request
	if !isCreate(req) {
		// Submitting an existing review as an approval: the scope checked it, and
		// GitHub binds it to the commit, so it goes as sent.
		if del.Mode == ghadapter.ModeManual {
			return nil, &ghapi.RefusalError{Status: http.StatusForbidden, Reason: "manual posting mode: only a new review goes up, as my pending review"}
		}
		return d.forward(ctx, req)
	}
	dr, err := d.newDraft(del)
	if err != nil {
		return nil, &ghapi.RefusalError{Status: http.StatusForbidden, Reason: err.Error()}
	}
	d.keepToDiff(ctx, dr, del.Marker)
	if err := d.createDraft(ctx, dr); err != nil {
		return nil, fmt.Errorf("cannot record the review: %w", err)
	}
	return d.send(ctx, dr)
}

// send puts dr up in its mode: a submitted review in auto, my pending review in
// manual. dr is sending.
func (d *Delivery) send(ctx context.Context, dr *Draft) (*ghcore.Response, error) {
	if dr.Mode == string(ghadapter.ModeManual) {
		return d.publish(ctx, dr)
	}
	return d.post(ctx, dr)
}

// Tick runs once per watch interval: drafts of closed PRs are discarded, pending
// reviews are followed, waiting drafts are retried, and drafts a crash or a lost
// answer left sending are settled by their markers.
func (d *Delivery) Tick(ctx context.Context) error {
	drafts, err := d.drafts(ctx, DraftWaiting, DraftPending)
	if err != nil {
		return err
	}
	var errs []error
	for _, dr := range drafts {
		if err := d.tick(ctx, dr); err != nil {
			errs = append(errs, fmt.Errorf("review draft %d on %s: %w", dr.ID, dr.Subject, err))
		}
	}
	return errors.Join(append(errs, d.Reconcile(ctx))...)
}

// Reconcile settles drafts left sending for longer than SettleAfter (today's
// reconcile_posting): found by marker means it landed, missing means it did not.
// Each settled draft's audit entry is settled with it, since api-proxy's own
// Reconcile leaves built-in calls to the built-in. A draft GitHub cannot be asked
// about stays for the next try. Run it at startup; Tick runs it too.
func (d *Delivery) Reconcile(ctx context.Context) error {
	drafts, err := d.drafts(ctx, DraftSending)
	if err != nil {
		return err
	}
	var errs []error
	for _, dr := range drafts {
		if d.now().Sub(dr.Updated) < SettleAfter {
			continue
		}
		if err := d.reconcile(ctx, dr); err != nil {
			errs = append(errs, fmt.Errorf("review draft %d on %s: %w", dr.ID, dr.Subject, err))
		}
	}
	return errors.Join(errs...)
}

func (d *Delivery) reconcile(ctx context.Context, dr *Draft) error {
	found, err := d.findMine(ctx, dr)
	if err != nil {
		return err
	}
	e := core.AuditEntry{Outcome: core.AuditFailed, Reason: "settled: its marker is not on the PR"}
	if found == nil {
		d.move(ctx, dr, DraftFailed, "interrupted, and its marker is not on the PR")
	} else {
		d.adopt(ctx, dr, found)
		e = core.AuditEntry{Outcome: core.AuditOK, Reason: "settled: its marker is on the PR",
			ResponseID: strconv.FormatInt(found.ID, 10), ResponseURL: found.HTMLURL, Status: http.StatusCreated}
	}
	return d.settleAudit(ctx, dr, e)
}

// settleAudit records what became of the call that handed dr over, unless the
// call already settled as ok.
func (d *Delivery) settleAudit(ctx context.Context, dr *Draft, out core.AuditEntry) error {
	m, ok := markers.ParseMarker(dr.Marker)
	if !ok {
		return nil
	}
	entries, err := d.Host.RunAudit(ctx, dr.RunID)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Seq != m.Call || e.Outcome == core.AuditOK {
			continue
		}
		e.Outcome, e.Reason = out.Outcome, out.Reason
		if out.Outcome == core.AuditOK {
			e.Status, e.ResponseID, e.ResponseURL = out.Status, out.ResponseID, out.ResponseURL
		}
		return d.Host.SettleAudit(ctx, e)
	}
	return nil
}

func (d *Delivery) tick(ctx context.Context, dr *Draft) error {
	state, err := d.prState(ctx, dr.Subject)
	if err != nil {
		return err
	}
	if state != "open" {
		d.move(ctx, dr, DraftDiscarded, "the PR is "+state)
		return nil
	}
	if dr.Status == DraftPending {
		return d.follow(ctx, dr)
	}
	if !d.move(ctx, dr, DraftSending, "") {
		return nil // api-proxy or another tick has it
	}
	_, err = d.send(ctx, dr)
	var re *ghapi.RefusalError
	if errors.As(err, &re) {
		return nil // rejected, and alerted already
	}
	return err
}

// prState is the PR's state from the watch's stored snapshot, which is fresh to
// the watch interval; GitHub is asked only when the watch has none.
func (d *Delivery) prState(ctx context.Context, k core.SubjectKey) (string, error) {
	snap, err := d.Host.GetSubject(ctx, k)
	if err == nil && snap.Key().Kind == ghcore.KindPR {
		if state, ok := snap.CEL()["state"].(string); ok {
			return state, nil
		}
	}
	if err != nil && !errors.Is(err, adapter.ErrNotFound) {
		return "", err
	}
	var pr struct {
		State string `json:"state"`
	}
	err = d.GitHub.Get(ctx, ghcore.TokenRead, fmt.Sprintf("/repos/%s/pulls/%d", ghclient.RefOf(k).Repo, ghclient.RefOf(k).Number), &pr)
	return pr.State, err
}

// newDraft is the draft for a new review: its body and comments are as api-proxy
// marked them.
func (d *Delivery) newDraft(del ghapi.Delivery) (*Draft, error) {
	b := del.Request.Body
	body, _ := b["body"].(string)
	commit := del.Request.CommitID()
	if commit == "" {
		// Inline comments refer to the diff at the head the agent reviewed.
		commit = del.Run.Version
	}
	comments := b["comments"]
	if comments == nil {
		comments = []any{}
	}
	if _, ok := comments.([]any); !ok {
		return nil, errors.New("comments must be an array")
	}
	raw, err := json.Marshal(comments)
	if err != nil {
		return nil, err
	}
	event := del.Request.Event()
	if del.Mode == ghadapter.ModeManual {
		event = "" // my pending review: only I submit it
	}
	now := d.now()
	return &Draft{
		RunID: del.Run.ID, Agent: del.Run.Agent, Subject: del.Run.Subject, CommitID: commit,
		Event: event, Body: body, Comments: raw, Mode: string(del.Mode), Status: DraftSending,
		Marker: del.Marker.String(), Created: now, Updated: now,
	}, nil
}

// keepToDiff moves dr's inline comments on paths outside the PR's diff into its
// body, which m marks again: GitHub refuses a whole review over one such path
// ("Path could not be resolved"), and the other comments would go with it. If
// the PR's files cannot be listed, the comments go as sent.
func (d *Delivery) keepToDiff(ctx context.Context, dr *Draft, m markers.Marker) {
	var comments []map[string]any
	if err := json.Unmarshal(dr.Comments, &comments); err != nil || len(comments) == 0 {
		return
	}
	files, err := d.prFiles(ctx, dr.Subject)
	if err != nil {
		d.log().Warn("review delivery: cannot list the PR's files, so the comments go as sent", "subject", dr.Subject, "err", err)
		return
	}
	kept, moved := []map[string]any{}, []string{}
	for _, c := range comments {
		if path, _ := c["path"].(string); files[path] {
			kept = append(kept, c)
		} else {
			moved = append(moved, outsideDiff(c))
		}
	}
	if len(moved) == 0 {
		return
	}
	raw, err := json.Marshal(kept)
	if err != nil {
		return
	}
	dr.Comments = raw
	body := strings.TrimSpace(markers.StripComments(dr.Body))
	dr.Body = markers.WithMarker(body+"\n\n"+strings.Join(moved, "\n\n"), m)
}

// outsideDiff is an inline comment written out for the review body.
func outsideDiff(c map[string]any) string {
	path, _ := c["path"].(string)
	body, _ := c["body"].(string)
	where := "`" + path + "`"
	if line, ok := c["line"].(float64); ok {
		if start, ok := c["start_line"].(float64); ok && start != line {
			where += fmt.Sprintf(" lines %d-%d", int(start), int(line))
		} else {
			where += fmt.Sprintf(" line %d", int(line))
		}
	}
	return fmt.Sprintf("On %s, outside this PR's diff:\n\n%s", where, strings.TrimSpace(markers.StripComments(body)))
}

// post sends an auto-mode review as a submitted review. GitHub refuses any new
// review while I have one pending (an agent's left from manual mode, or mine), so
// on that refusal the one-pending-review rules apply and it tries once more.
func (d *Delivery) post(ctx context.Context, dr *Draft) (*ghcore.Response, error) {
	resp, err := d.create(ctx, dr)
	if err == nil && onePendingRefusal(resp) {
		if resp, done, err := d.makeRoom(ctx, dr); done || err != nil {
			return resp, err
		}
		resp, err = d.create(ctx, dr)
	}
	if err != nil || resp.Status >= 500 {
		return d.settleUnknown(ctx, dr, unknownReason(resp, err))
	}
	return d.answered(ctx, dr, resp, DraftPosted)
}

// publish puts a manual-mode draft up as my pending review, after the
// one-pending-review rules. dr is sending.
func (d *Delivery) publish(ctx context.Context, dr *Draft) (*ghcore.Response, error) {
	if resp, waited, err := d.makeRoom(ctx, dr); waited || err != nil {
		return resp, err
	}
	resp, err := d.create(ctx, dr)
	if err != nil || resp.Status >= 500 {
		return d.settleUnknown(ctx, dr, unknownReason(resp, err))
	}
	return d.answered(ctx, dr, resp, DraftPending)
}

// onePendingRefusal says GitHub refused a new review because I have one pending.
func onePendingRefusal(resp *ghcore.Response) bool {
	return resp.Status == http.StatusUnprocessableEntity && bytes.Contains(resp.Body, []byte("one pending review"))
}

// makeRoom applies the one-pending-review rules before dr is created: an older
// agent pending review is deleted, my own is waited behind, and one that already
// carries dr's marker is adopted. done means the answer is resp and nothing is to
// be created.
func (d *Delivery) makeRoom(ctx context.Context, dr *Draft) (resp *ghcore.Response, done bool, err error) {
	reviews, err := d.reviews(ctx, dr.Subject)
	if err != nil {
		resp, err = d.wait(ctx, dr, "GitHub could not be asked for my pending review: "+err.Error())
		return resp, true, err
	}
	p := d.myPending(reviews)
	switch {
	case p == nil:
		return nil, false, nil
	case d.carries(p, dr.Marker):
		// An earlier try landed after all; adopt it.
		d.adopt(ctx, dr, p)
		return reviewResponse(p), true, nil
	case d.agents(ctx, p):
		if err := d.deletePending(ctx, dr.Subject, p.ID); err != nil {
			resp, err = d.wait(ctx, dr, "cannot delete the older agent pending review: "+err.Error())
			return resp, true, err
		}
		if old, err := d.draftByReviewID(ctx, p.ID); err == nil {
			d.move(ctx, old, DraftSuperseded, fmt.Sprintf("replaced by draft %d", dr.ID))
		}
		return nil, false, nil
	default:
		resp, err = d.wait(ctx, dr, "my own pending review is open on this PR")
		return resp, true, err
	}
}

// answered records GitHub's answer to a create: 2xx moves dr to ok, a refused
// review is rejected and alerted, and any other 4xx fails with GitHub's answer
// passed to the agent.
func (d *Delivery) answered(ctx context.Context, dr *Draft, resp *ghcore.Response, ok DraftStatus) (*ghcore.Response, error) {
	switch {
	case resp.Status/100 == 2:
		var r struct {
			ID int64 `json:"id"`
		}
		_ = json.Unmarshal(resp.Body, &r)
		dr.ReviewID = r.ID
		d.move(ctx, dr, ok, "")
		return resp, nil
	case resp.Status == http.StatusBadRequest || resp.Status == http.StatusUnprocessableEntity:
		msg := githubMessage(resp.Body)
		d.move(ctx, dr, DraftRejected, msg)
		d.alert(ctx, AlertRefused, fmt.Sprintf("%s: GitHub refused %s's review (HTTP %d): %s", dr.Subject, dr.Agent, resp.Status, msg))
		return nil, &ghapi.RefusalError{Status: http.StatusForbidden, Reason: fmt.Sprintf("GitHub refused the review (HTTP %d): %s", resp.Status, msg)}
	default:
		d.move(ctx, dr, DraftFailed, fmt.Sprintf("GitHub answered HTTP %d: %s", resp.Status, githubMessage(resp.Body)))
		return resp, nil
	}
}

// settleUnknown looks for dr's marker after a create whose outcome is unknown:
// found means it landed. If GitHub cannot be asked, dr stays sending and the
// agent gets a 502, which api-proxy records as unknown; Tick settles it later.
func (d *Delivery) settleUnknown(ctx context.Context, dr *Draft, why string) (*ghcore.Response, error) {
	found, err := d.findMine(ctx, dr)
	switch {
	case err != nil:
		return refusalResponse(http.StatusBadGateway, why+"; cannot look for its marker yet, so it is settled later"), nil
	case found == nil:
		d.move(ctx, dr, DraftFailed, why)
		return nil, fmt.Errorf("%s; its marker is not on the PR, so it did not land", why)
	}
	d.adopt(ctx, dr, found)
	return reviewResponse(found), nil
}

// wait keeps a manual draft for Tick to retry and tells the agent.
func (d *Delivery) wait(ctx context.Context, dr *Draft, why string) (*ghcore.Response, error) {
	d.move(ctx, dr, DraftWaiting, why)
	body, _ := json.Marshal(map[string]any{
		"waiting": why + "; the review is kept as a draft and goes up as my pending review once nothing is in its way",
		"draft":   dr.ID,
	})
	return &ghcore.Response{Status: http.StatusAccepted, Header: jsonHeader(), Body: body}, nil
}

// adopt records a review found on GitHub as dr's.
func (d *Delivery) adopt(ctx context.Context, dr *Draft, r *ghReview) {
	dr.ReviewID = r.ID
	to := DraftPosted
	if r.State == "PENDING" {
		to = DraftPending
	}
	d.move(ctx, dr, to, "")
}

// follow checks a pending review: did I submit it, delete it, or neither?
func (d *Delivery) follow(ctx context.Context, dr *Draft) error {
	var r ghReview
	err := d.GitHub.Get(ctx, ghcore.TokenWrite, fmt.Sprintf("/repos/%s/pulls/%d/reviews/%d", ghclient.RefOf(dr.Subject).Repo, ghclient.RefOf(dr.Subject).Number, dr.ReviewID), &r)
	switch {
	case ghclient.IsNotFound(err):
		d.move(ctx, dr, DraftDiscarded, "my pending review was deleted")
		return nil
	case err != nil:
		return err
	case r.State == "PENDING":
		return nil
	}
	path := fmt.Sprintf("/repos/%s/pulls/%d/reviews/%d/comments?per_page=100", ghclient.RefOf(dr.Subject).Repo, ghclient.RefOf(dr.Subject).Number, dr.ReviewID)
	got, err := ghclient.GetAll[inline](ctx, d.GitHub, ghcore.TokenWrite, path, "")
	if err != nil {
		return err
	}
	var sent []inline
	if err := json.Unmarshal(dr.Comments, &sent); err != nil {
		return fmt.Errorf("stored comments: %w", err)
	}
	if !d.move(ctx, dr, DraftPosted, "") {
		return nil
	}
	var errs []error
	for i, f := range feedback(sent, got) {
		line := 0
		if f.Comment.Line != nil {
			line = *f.Comment.Line
		}
		errs = append(errs, d.addFeedback(ctx, dr, i, core.Feedback{
			Subject: dr.Subject, Path: f.Comment.Path, Line: line,
			Finding: strings.TrimSpace(markers.StripComments(f.Comment.Body)), Signal: f.Signal, At: d.now(),
		}))
	}
	return errors.Join(errs...)
}

// move sets dr's status if its record is still as dr read it, and reports
// whether it did. A store error is logged: the draft keeps its old status and is
// looked at again.
func (d *Delivery) move(ctx context.Context, dr *Draft, to DraftStatus, why string) bool {
	next := *dr
	next.Status, next.Error, next.Updated = to, why, d.now()
	ok, err := d.update(ctx, &next)
	if err != nil {
		d.log().Error("review delivery: recording a draft", "draft", dr.ID, "status", to, "err", err)
	}
	if ok {
		*dr = next
	}
	return ok
}

// create sends dr as a new review with the write token: no event makes it my
// pending review.
func (d *Delivery) create(ctx context.Context, dr *Draft) (*ghcore.Response, error) {
	payload := map[string]any{"commit_id": dr.CommitID, "body": dr.Body, "comments": dr.Comments}
	if dr.Event != "" {
		payload["event"] = dr.Event
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return d.GitHub.REST(ctx, ghcore.RESTRequest{
		Token: ghcore.TokenWrite, Method: http.MethodPost, Path: reviewsPath(ghclient.RefOf(dr.Subject)), Body: body,
	})
}

// forward sends a request as the agent made it, with the write token.
func (d *Delivery) forward(ctx context.Context, req *ghapi.Request) (*ghcore.Response, error) {
	if req.GraphQL {
		if req.Field == "" {
			return nil, &ghapi.RefusalError{Status: http.StatusForbidden, Reason: "a GraphQL review names its mutation"}
		}
		// GitHub names every mutation's input type after it.
		r := []rune(req.Field)
		r[0] = unicode.ToUpper(r[0])
		doc := fmt.Sprintf("mutation($input: %sInput!) { %s(input: $input) { clientMutationId } }", string(r), req.Field)
		return d.GitHub.GraphQL(ctx, ghcore.GraphQLRequest{Token: ghcore.TokenWrite, Query: doc, Variables: map[string]any{"input": req.Body}})
	}
	body, err := json.Marshal(req.Body)
	if err != nil {
		return nil, err
	}
	path := req.Path
	if len(req.Query) > 0 {
		path += "?" + req.Query.Encode()
	}
	return d.GitHub.REST(ctx, ghcore.RESTRequest{Token: ghcore.TokenWrite, Method: req.Method, Path: path, Body: body})
}

// isCreate reports whether req makes a new review, as opposed to submitting one.
func isCreate(req *ghapi.Request) bool {
	return !req.GraphQL && req.Method == http.MethodPost &&
		req.Path == reviewsPath(ghclient.Ref{Repo: req.Repo, Number: req.Number})
}

func reviewsPath(k ghclient.Ref) string {
	return fmt.Sprintf("/repos/%s/pulls/%d/reviews", k.Repo, k.Number)
}

func (d *Delivery) now() time.Time {
	if d.Clock == nil {
		return time.Now()
	}
	return d.Clock.Now()
}

func (d *Delivery) log() *slog.Logger {
	if d.Log == nil {
		return slog.Default()
	}
	return d.Log
}

func (d *Delivery) alert(ctx context.Context, kind, message string) {
	if err := d.Host.Alert(ctx, kind, message); err != nil {
		d.log().Error("review delivery: sending an alert", "kind", kind, "err", err)
	}
}

func unknownReason(resp *ghcore.Response, err error) string {
	if err != nil {
		return "GitHub did not answer: " + err.Error()
	}
	return fmt.Sprintf("GitHub answered HTTP %d", resp.Status)
}

// githubMessage is GitHub's short account of an error: its message and errors.
func githubMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
		Errors  []any  `json:"errors"`
	}
	_ = json.Unmarshal(body, &e)
	parts := []string{}
	if e.Message != "" {
		parts = append(parts, e.Message)
	}
	for _, x := range e.Errors {
		switch v := x.(type) {
		case string:
			parts = append(parts, v)
		case map[string]any:
			if m, ok := v["message"].(string); ok {
				parts = append(parts, m)
			}
		}
	}
	msg := strings.Join(parts, ": ")
	if msg == "" {
		msg = "no reason given"
	}
	if len(msg) > 300 {
		msg = msg[:300]
	}
	return msg
}

func jsonHeader() http.Header { return http.Header{"Content-Type": {"application/json"}} }

func refusalResponse(status int, reason string) *ghcore.Response {
	body, _ := json.Marshal(core.Refusal{Refused: reason})
	return &ghcore.Response{Status: status, Header: jsonHeader(), Body: body}
}

func reviewResponse(r *ghReview) *ghcore.Response {
	body, _ := json.Marshal(r)
	return &ghcore.Response{Status: http.StatusCreated, Header: jsonHeader(), Body: body}
}
