package loadtest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	"github.com/jgchn/jingles/engine/internal/agentfile"
)

func docReviewer(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "doc-pr-reviewer.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\nYou review one PR.\n"
}

func TestDesignDocReviewer(t *testing.T) {
	a, err := agentfile.Parse("pr-reviewer.md", docReviewer(t), testAdapters())
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if a.Name != "pr-reviewer" || a.Runtime != core.RuntimeClaude || a.Checkout != core.CheckoutRead || a.Model != "inherit" {
		t.Errorf("agent = %+v", a)
	}
	if strings.Join(a.Tools, ",") != "Bash,Read,Grep,Glob,Write" {
		t.Errorf("tools = %v", a.Tools)
	}
	if src := a.Source; src.Connection != "github" || src.Kind != ghcore.KindPR || src.Every != time.Minute || src.Options["ignore_checks"] != "review.ignore_checks" {
		t.Errorf("source = %+v", src)
	}
	if strings.Join(a.Triggers.Names(), ",") != "new_code,requested,human" {
		t.Errorf("triggers = %v", a.Triggers.Names())
	}
	if strings.Join(a.Hold.For, ",") != "new_code,first_sight" || a.Hold.Ack.Reaction != "eyes" {
		t.Errorf("hold = %+v", a.Hold)
	}
	for text, want := range map[string]bool{"PTAL please": true, "can you re-review?": true, "Rereview": true, "ptally": false} {
		if a.Hold.Ack.Match.MatchString(text) != want {
			t.Errorf("ack match %q != %v", text, want)
		}
	}
	if a.ResultLine != "VERDICT" || strings.Join(a.EndStates(), ",") != "CLOSED,CONTINUE,READY,REJECT" {
		t.Errorf("ends = %v", a.EndStates())
	}
	if c := a.Ends["CONTINUE"]; c.Next != "pr-fixer" || c.If.Program() == nil {
		t.Errorf("CONTINUE = %+v", c)
	}
	if r := a.Ends["READY"]; r.Ping != "ready" || r.Until.Program() == nil || r.Do != "" {
		t.Errorf("READY = %+v", r)
	}
	if a.Ends["REJECT"].Do != "github.dismiss_stale_approvals" {
		t.Error("REJECT should dismiss stale approvals")
	}
	if !a.UsesSandbox() {
		t.Error("a reviewer with Bash and a checkout gets the sandbox")
	}

	// The compiled expressions run.
	ctx := context.Background()
	held := map[string]any{
		"new": map[string]any{"ci": map[string]any{"state": "none"}}, "held_for": 6 * time.Minute, "me": "jgchn",
	}
	if ok, err := a.Hold.Until.Bool(ctx, held); !ok || err != nil {
		t.Errorf("hold.until after 5m without checks = %v, %v", ok, err)
	}
	held["new"] = map[string]any{"ci": map[string]any{"state": "awaiting_approval"}}
	if ok, _ := a.Hold.Until.Bool(ctx, held); ok {
		t.Error("awaiting_approval must keep the hold shut")
	}
	mine := map[string]any{"subject": map[string]any{"author": "jgchn"}, "me": "jgchn"}
	if ok, err := a.Ends["CONTINUE"].If.Bool(ctx, mine); !ok || err != nil {
		t.Errorf("CONTINUE if on my PR = %v, %v", ok, err)
	}
}
