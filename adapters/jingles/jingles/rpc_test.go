package jingles_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/conformance"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/jingles/jingles"
)

var t0 = time.Date(2026, 12, 5, 13, 0, 0, 0, time.UTC)

// Opened with only its name and a Host, as in its own pod, the API reads the
// store through the host API.
func TestOverRPC(t *testing.T) {
	ctx := context.Background()
	h := adaptertest.NewHost()
	pr := adaptertest.Key(adaptertest.KindItem, "7")
	h.AddRun(&core.Run{ID: 1, Agent: "pr-reviewer", Subject: pr, Status: core.RunSucceeded, EndState: "READY", CreatedAt: t0.Add(-time.Hour)})
	h.AddSubject(&adaptertest.Subject{Kind: adaptertest.KindItem, ID: "7"})
	api := conformance.Start(t, jingles.Info, adapter.Connection{Name: jingles.Name}, h).Handle.(adapter.API)
	call := adapter.Call{Run: &core.Run{ID: 2, Agent: "daily-digest"}, Method: http.MethodGet, Path: "/runs",
		RawQuery: "since=" + t0.Add(-24*time.Hour).Format(time.RFC3339) + "&until=" + t0.Format(time.RFC3339),
		Log:      &adaptertest.Ledger{Host: h, E: core.AuditEntry{RunID: 2, Agent: "daily-digest"}}}
	resp, err := api.Handle(ctx, call, adapter.Grant{Agent: "daily-digest", Read: []adapter.Act{{Action: jingles.ActionRuns}}})
	var got struct{ Runs []jingles.Run }
	if err != nil || resp.Status != http.StatusOK || json.Unmarshal(resp.Body, &got) != nil ||
		len(got.Runs) != 1 || got.Runs[0].EndState != "READY" || got.Runs[0].Label != "7" {
		t.Errorf("runs: %v %d %s", err, resp.Status, resp.Body)
	}
}
