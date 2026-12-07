package jingles_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/conformance"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/jingles/jingles"
)

// The jingles adapter has no outside system: its mock connection is the
// adaptertest Host, whose store it reads.
func TestConformance(t *testing.T) {
	h := adaptertest.NewHost()
	pr := adaptertest.Key(adaptertest.KindItem, "7")
	h.AddRun(&core.Run{ID: 1, Agent: "pr-reviewer", Subject: pr, Status: core.RunSucceeded, EndState: "READY", CreatedAt: t0.Add(-time.Hour)})
	h.AddSubject(&adaptertest.Subject{Kind: adaptertest.KindItem, ID: "7"})
	digest := &core.Run{ID: 2, Agent: "daily-digest"}
	h.AddRun(digest)
	window := "since=" + t0.Add(-24*time.Hour).Format(time.RFC3339) + "&until=" + t0.Format(time.RFC3339)
	runs := adapter.Call{Run: digest, Method: http.MethodGet, Path: "/runs", RawQuery: window}
	// Its own run, so the cases before it do not count toward its max.
	again := runs
	again.Run = &core.Run{ID: 3, Agent: "daily-digest"}
	audit := adapter.Call{Run: digest, Method: http.MethodGet, Path: "/audit", RawQuery: window}
	grant := func(acts ...adapter.Act) adapter.Grant { return adapter.Grant{Agent: "daily-digest", Read: acts} }
	both := grant(adapter.Act{Action: jingles.ActionRuns}, adapter.Act{Action: jingles.ActionAudit})
	conformance.Run(t, conformance.Config{
		Info:       jingles.Info,
		Connection: adapter.Connection{Name: jingles.Name},
		Host:       h,
		Calls: []conformance.Call{
			{Name: "runs", Call: runs, Grant: both, Action: jingles.ActionRuns},
			{Name: "audit", Call: audit, Grant: both, Action: jingles.ActionAudit},
			{Name: "audit not granted", Call: audit, Grant: grant(adapter.Act{Action: jingles.ActionRuns}), Action: jingles.ActionAudit, Refused: true},
			{Name: "unknown path", Call: adapter.Call{Run: digest, Method: http.MethodGet, Path: "/prompts"}, Grant: both, Refused: true},
			{Name: "a write", Call: adapter.Call{Run: digest, Method: http.MethodPost, Path: "/runs"}, Grant: both, Refused: true},
			{Name: "runs past its max", Call: again, Grant: grant(adapter.Act{Action: jingles.ActionRuns, Max: 1}),
				Action: jingles.ActionRuns, Refused: true, Times: 2},
		},
	})
}
