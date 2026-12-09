package scopetest

import (
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapters/github/enginetest/shipped"
	"github.com/jgchn/jingles/engine/harness"
)

var llmAgents = []string{"pr-reviewer", "pr-fixer", "issue-reviewer", "issue-implementer"}

// The shipped agent set loads, and the four LLM agents in it are valid, granted,
// and keep the shape their callers rely on.
func TestShippedAgents(t *testing.T) {
	set, err := harness.LoadAgents(shipped.AgentFiles(t), testAdapters(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range set.Problems {
		for _, name := range llmAgents {
			if p.Agent == name || p.File == name+".md" {
				t.Errorf("%s: %v", name, p.Err)
			}
		}
	}
	cfg := shippedConfig(t)
	want := map[string]struct {
		subject, resultLine string
		ends                []string
	}{
		"pr-reviewer":       {"pr", "VERDICT", []string{"CLOSED", "CONTINUE", "OBSOLETE", "READY", "REJECT"}},
		"pr-fixer":          {"pr", "STATUS", []string{"BLOCKED", "CONTINUE", "DONE", "OBSOLETE"}},
		"issue-reviewer":    {"issue", "VERDICT", []string{"ACTED", "NOTHING", "REOPENED"}},
		"issue-implementer": {"issue", "STATUS", []string{"ALREADY_DONE", "BLOCKED", "DONE", "NEEDS_INPUT"}},
	}
	// Every shipped agent's grant fits its source: subjects: against the kind, and
	// nothing off the source's connection without a target.
	for name, a := range set.Agents {
		if a.Source != nil && cfg.Agents[name] != nil {
			if err := cfg.CheckAgent(name, a.Source.Conn(), a.Source.Adapter, a.Source.Kind); err != nil {
				t.Error(err)
			}
		}
	}
	for _, name := range llmAgents {
		a := set.Agents[name]
		if a == nil {
			t.Errorf("%s is not in the set", name)
			continue
		}
		w := want[name]
		if string(a.Source.Kind) != w.subject || a.ResultLine != w.resultLine || strings.Join(a.EndStates(), " ") != strings.Join(w.ends, " ") {
			t.Errorf("%s: watches %s, ends %s %v; want %s, %s %v", name, a.Source.Kind, a.ResultLine, a.EndStates(), w.subject, w.resultLine, w.ends)
		}
		if cfg.Grant(name, "github") == nil {
			t.Errorf("%s has no grant", name)
		}
		// The prompt learns the grant from the run; the file never restates it.
		if g := harness.RenderGrant(cfg, name, "github"); !strings.Contains(g, "Act:") {
			t.Errorf("%s's rendered grant: %s", name, g)
		}
		for _, old := range []string{"REVIEW_OUT", "FIX_OUT", "TRIAGE_OUT", "IMPL_OUT", "JINGLES_ISSUE_CONTEXT", "JINGLES_REVIEW_CONTEXT", "JINGLES_CI_LOGS"} {
			if strings.Contains(a.Body, old) {
				t.Errorf("%s still mentions $%s", name, old)
			}
		}
	}
	prompt := set.Files[harness.ClusterPrompt]
	for _, v := range []string{"$JINGLES_GRANT", "$JINGLES_HELPERS", "$JINGLES_SUBJECT_URL", "$JINGLES_RUN_CONTEXT", "$JINGLES_START_HEAD", "$JINGLES_POSTING", "code 3"} {
		if !strings.Contains(prompt, v) {
			t.Errorf("cluster-prompt.md does not use %s", v)
		}
	}
	for _, old := range []string{"REVIEW_OUT", "FIX_OUT", "TRIAGE_OUT", "IMPL_OUT", "does it for you"} {
		if strings.Contains(prompt, old) {
			t.Errorf("cluster-prompt.md still says %s", old)
		}
	}
}

// No shipped text has an em dash, or an en dash or double hyphen standing in for one.
func TestShippedTextHasNoDashes(t *testing.T) {
	set, err := harness.LoadAgents(shipped.AgentFiles(t), testAdapters(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range append(llmAgents, "cluster-prompt") {
		text := set.Files[name+".md"]
		for _, bad := range []string{"\u2014", "\u2013", " " + "--" + " "} {
			if strings.Contains(text, bad) {
				t.Errorf("%s.md contains %q", name, bad)
			}
		}
	}
}
