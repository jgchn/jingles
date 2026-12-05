package conformance_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/conformance"
	"github.com/jgchn/jingles/adapterkit/core"
)

// The suite as an adapter's test runs it, here against the full fake.
func TestFullFake(t *testing.T) {
	at := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	things := adaptertest.NewThings(
		&adaptertest.Thing{ID: "a", Rev: 1, At: at, TTL: time.Hour, Tags: []string{"x"}, Extra: []any{1, "two"}},
		&adaptertest.Thing{ID: "b", Rev: 4, At: at, Steps: []adaptertest.Step{{Name: "lint", Took: time.Second}}},
	)
	key := core.SubjectKey{Origin: adaptertest.FullName, Kind: adaptertest.KindThing, ID: "a"}
	run := &core.Run{ID: 1, Agent: "bot", Subject: key}
	read := adapter.Grant{Agent: "bot", Read: []adapter.Act{{Action: adaptertest.ActionRead}}}
	write := adapter.Grant{Agent: "bot", Act: []adapter.Act{{Action: adaptertest.ActionWrite, Max: 1}}}
	conformance.Run(t, conformance.Config{
		Info:       adaptertest.FullInfo(things),
		Connection: adapter.Connection{Name: adaptertest.FullName, Secrets: map[string][]byte{"token": []byte("t")}},
		Polls: []conformance.Poll{
			{Name: "unchanged", Watch: adapter.Watch{Kind: adaptertest.KindThing, Agents: map[string]adapter.Grant{"bot": read}, Now: at}},
			{Name: "refreshed", Watch: adapter.Watch{Kind: adaptertest.KindThing, Now: at}, Refresh: true},
			{
				Name:  "a new revision",
				Watch: adapter.Watch{Kind: adaptertest.KindThing, Now: at},
				Between: func(*testing.T) {
					th := things.Get("b")
					th.Rev++
					things.Set(th)
				},
				Check: func(t *testing.T, first, second []adapter.Change) {
					if second[1].New.Version() != "5" {
						t.Errorf("b is at %s", second[1].New.Version())
					}
				},
			},
		},
		Calls: []conformance.Call{
			{Name: "read", Call: adapter.Call{Run: run, Method: http.MethodGet, Path: "/things/a"}, Grant: read, Action: adaptertest.ActionRead},
			{Name: "write not granted", Call: adapter.Call{Run: run, Method: http.MethodPost, Path: "/things/a"}, Grant: read, Action: adaptertest.ActionWrite, Refused: true},
			{Name: "unknown", Call: adapter.Call{Run: run, Method: http.MethodDelete, Path: "/things/a"}, Grant: read, Refused: true},
			{Name: "write past its max", Call: adapter.Call{Run: run, Method: http.MethodPost, Path: "/things/a", Body: []byte("y")},
				Grant: write, Action: adaptertest.ActionWrite, Refused: true, Times: 2},
		},
		Runs: []adapter.Run{{ID: 1, Agent: "bot", Subject: key, Worktree: "/wt/1"}},
		Ends: []conformance.End{{
			Name: "finish", Action: adaptertest.EndFinish, Run: adapter.Run{ID: 1, Agent: "bot", Subject: key},
			Check: func(t *testing.T) {
				if !things.Get("a").Done {
					t.Error("a is not done")
				}
			},
		}},
		Notifies: []conformance.Notify{{
			Name: "ping", To: "me", Text: "hi",
			Check: func(t *testing.T) {
				if got := things.Notified(); !slices.Equal(got, []string{"me: hi"}) {
					t.Errorf("notified %q", got)
				}
			},
		}},
	})
}
