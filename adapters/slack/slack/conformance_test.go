package slack_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/conformance"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/slack/slack"
	"github.com/jgchn/jingles/adapters/slack/slacktest"
)

// The adapter as its pod runs it, pointed at the fake Slack by slack.EnvURL.
func TestConformance(t *testing.T) {
	fake := &slacktest.Fake{}
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	t.Setenv(slack.EnvURL, srv.URL)

	key := core.SubjectKey{Origin: "schedule", Kind: "slot", ID: "daily-digest@2026-12-05T09:00"}
	run := func(id int64) *core.Run { return &core.Run{ID: id, Agent: "daily-digest", Subject: key} }
	post := func(id int64, body string) adapter.Call {
		return adapter.Call{Run: run(id), Method: http.MethodPost, Path: "/post", Body: []byte(body)}
	}
	granted := adapter.Grant{Agent: "daily-digest", Act: []adapter.Act{{Action: slack.ActionPost}}}
	once := adapter.Grant{Agent: "daily-digest", Act: []adapter.Act{{Action: slack.ActionPost, Max: 1}}}
	conformance.Run(t, conformance.Config{
		Info: slack.Info,
		Connection: adapter.Connection{
			Name: "slack-digest",
			Secrets: map[string][]byte{
				"digest": []byte(slack.WebhookPrefix + "services/T0/B0/digest"),
				"alerts": []byte(slack.WebhookPrefix + "services/T0/B0/alerts"),
			},
			Actions: map[string]json.RawMessage{slack.ActionPost: json.RawMessage(`{"webhook": "digest"}`)},
		},
		Calls: []conformance.Call{
			{Name: "post", Call: post(1, `{"text": "Today's runs"}`), Grant: granted, Action: slack.ActionPost},
			{Name: "not granted", Call: post(2, `{"text": "hi"}`), Grant: adapter.Grant{Agent: "daily-digest"}, Action: slack.ActionPost, Refused: true},
			{Name: "a webhook the action does not reach", Call: post(3, `{"webhook": "alerts", "text": "hi"}`), Grant: granted, Action: slack.ActionPost, Refused: true},
			{Name: "unknown path", Call: adapter.Call{Run: run(4), Method: http.MethodGet, Path: "/history"}, Grant: granted, Refused: true},
			{Name: "post past its max", Call: post(5, `{"text": "again"}`), Grant: once, Action: slack.ActionPost, Refused: true, Times: 2},
		},
		Notifies: []conformance.Notify{{
			Name: "alert", To: "alerts", Text: "Ready to merge",
			Check: func(t *testing.T) {
				posts := fake.Posts()
				if len(posts) == 0 || posts[len(posts)-1].Webhook != "services/T0/B0/alerts" || posts[len(posts)-1].Text() != "Ready to merge" {
					t.Errorf("posts %+v", posts)
				}
			},
		}},
	})
	var digest []string
	for _, p := range fake.Posts() {
		if p.Webhook == "services/T0/B0/digest" {
			digest = append(digest, p.Text())
		}
	}
	if len(digest) != 2 || digest[0] != "Today's runs" || digest[1] != "again" {
		t.Errorf("digest posts %q", digest)
	}
}
