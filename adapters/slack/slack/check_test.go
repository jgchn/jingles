package slack

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/adapter"
)

// A connection's actions are checked when config.yaml loads: slack.post is the
// only action, its webhooks are the connection's secrets, and it takes no
// routes.
func TestCheckActions(t *testing.T) {
	check := func(actions map[string]string) error {
		d := adapter.Definitions{Actions: map[string]json.RawMessage{}, Secrets: []string{"digest"}}
		for k, v := range actions {
			d.Actions[k] = json.RawMessage(v)
		}
		_, err := checkActions(d)
		return err
	}
	if err := check(map[string]string{ActionPost: `{"webhook":"digest"}`}); err != nil {
		t.Errorf("a post to the digest: %v", err)
	}
	for _, tt := range []struct {
		name    string
		actions map[string]string
		want    string
	}{
		{"unknown webhook", map[string]string{ActionPost: `{"webhook":["digest","team"]}`}, `webhook "team" is not one of the connection's secrets`},
		{"unknown action", map[string]string{ActionPost: `{"webhook":"digest"}`, "slack.dm": `{}`}, "actions.slack.dm: a slack connection's only action is slack.post"},
		{"routes", map[string]string{ActionPost: `{"builtin":"push"}`}, "unknown field builtin"},
	} {
		if err := check(tt.actions); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, err, tt.want)
		}
	}
}

// Alerts go to one of the connection's webhooks.
func TestCheckAlertTo(t *testing.T) {
	d := adapter.Definitions{Secrets: []string{"alerts", "digest"}}
	if err := Info.CheckAlertTo("alerts", d); err != nil {
		t.Errorf("the alerts webhook: %v", err)
	}
	if err := Info.CheckAlertTo("team", d); err == nil || !strings.Contains(err.Error(), `alerts.to: want one of the connection's webhooks (alerts, digest), got "team"`) {
		t.Errorf("another webhook: %v", err)
	}
}
