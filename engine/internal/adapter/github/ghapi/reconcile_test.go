package ghapi

import (
	"errors"
	"testing"

	"github.com/jgchn/jingles/engine/internal/adapter/github/markers"
	"github.com/jgchn/jingles/engine/internal/core"
)

// A marker settles a post only when I wrote the item it is on: anyone can paste
// a marker into a comment, which would make a lost post look landed.
func TestOnlyMyMarkersSettle(t *testing.T) {
	list := "GET " + issueComments + "?per_page=100"
	empty := []any{}
	item := func(login string, m markers.Marker) any {
		return map[string]any{"id": 9, "user": map[string]any{"login": login}, "body": "Done.\n\n" + m.String()}
	}
	setup := func(t *testing.T, login string) (*harness, string, *core.Run) {
		h := newHarness(t)
		h.gh.restErr["POST "+issueComments] = errors.New("timeout")
		token, run := h.newRun("tester")
		h.gh.on(list, 200, []any{item(login, markers.Marker{Agent: "tester", Run: run.ID, Call: 1, SHA: head})})
		h.gh.on("GET /repos/"+repo+"/pulls/42/comments?per_page=100", 200, empty)
		h.gh.on("GET /repos/"+repo+"/pulls/42/reviews?per_page=100", 200, empty)
		return h, token, run
	}

	for login, want := range map[string]core.AuditOutcome{"mallory": core.AuditFailed, "JGChn": core.AuditOK} {
		h, token, run := setup(t, login)
		h.do(token, "POST", "/github"+issueComments, map[string]any{"body": "Done."})
		if e := h.last(run.ID); e.Outcome != want {
			t.Errorf("a marker by %s: %s (%s), want %s", login, e.Outcome, e.Reason, want)
		}
	}

	// At startup too.
	h, _, run := setup(t, "mallory")
	e := core.AuditEntry{RunID: run.ID, At: t0, Agent: "tester", Subject: prKey, Method: "POST", Action: "pr.comment",
		Path: "/github" + issueComments, Outcome: core.AuditPending, Marker: markers.Marker{Agent: "tester", Run: run.ID, Call: 1, SHA: head}.String()}
	if err := h.st.AppendAudit(ctx, &e); err != nil {
		t.Fatal(err)
	}
	if err := h.p.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if got := h.last(run.ID); got.Outcome != core.AuditFailed {
		t.Errorf("reconciled: %s (%s)", got.Outcome, got.Reason)
	}
}
