package agentfile

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/engine/internal/core"
)

func docReviewer(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "doc-pr-reviewer.md"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\nYou review one PR.\n"
}

const fixer = `---
kind: agent
name: pr-fixer
description: "Keeps one of my PRs moving."
model: inherit
tools: [Bash, Read, Grep, Glob, Edit, Write]
checkout: write
watch: { subject: pr }
triggers:
  ci_failed: new.ci.state == "failure" && old.ci.state != "failure"
result_line: STATUS
rounds: 5
stuck: BLOCKED
ends:
  CONTINUE: { next: pr-reviewer }
  DONE: {}
  BLOCKED: { ping: blocked }
---
You fix one PR.
`

const assigner = `---
kind: agent
name: pr-assigner
runtime: script
run: assigner.py
checkout: read
watch: { subject: pr, every: 5m }
triggers:
  new_pr: old == null
---
# When a PR needs my review
`

func TestDesignDocReviewer(t *testing.T) {
	a, err := Parse("pr-reviewer.md", docReviewer(t))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if a.Name != "pr-reviewer" || a.Runtime != core.RuntimeClaude || a.Checkout != core.CheckoutRead || a.Model != "inherit" {
		t.Errorf("agent = %+v", a)
	}
	if strings.Join(a.Tools, ",") != "Bash,Read,Grep,Glob,Write" {
		t.Errorf("tools = %v", a.Tools)
	}
	if a.Watch.Subject != core.KindPR || a.Watch.Every != time.Minute || a.Watch.IgnoreChecks != "review.ignore_checks" {
		t.Errorf("watch = %+v", a.Watch)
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
	if a.Ends["READY"].Ping != "ready" {
		t.Error("READY should ping ready")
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

func TestInstallForm(t *testing.T) {
	a, err := Parse("pr-reviewer.md", docReviewer(t))
	if err != nil {
		t.Fatal(err)
	}
	got := a.InstallForm()
	head, body, err := splitFrontmatter(got)
	if err != nil {
		t.Fatal(err)
	}
	want := "name: pr-reviewer\n" +
		"description: Reviews a GitHub PR on the Jingles cluster and posts what the author must act on as one review. Ends with a VERDICT line.\n" +
		"tools: Bash, Read, Grep, Glob, Write\n" +
		"model: inherit\n"
	if head != strings.TrimSuffix(want, "\n") {
		t.Errorf("install frontmatter =\n%s\nwant\n%s", head, want)
	}
	if body != "\nYou review one PR.\n" {
		t.Errorf("body = %q", body)
	}
	for _, k := range []string{"watch", "hold", "ends", "kind", "checkout", "triggers"} {
		if strings.Contains(head, k+":") {
			t.Errorf("install form keeps engine key %s", k)
		}
	}
}

func TestParseErrors(t *testing.T) {
	base := fixer
	tests := []struct {
		name, from, to, want string
	}{
		{"unknown tool", "Edit, Write]", "Edit, Write, WebFetch]", `tool "WebFetch" is not allowed`},
		{"Edit without a write checkout", "checkout: write", "checkout: read", "Edit needs checkout: write"},
		{"tool twice", "[Bash, Read,", "[Bash, Bash, Read,", "listed twice"},
		{"grant key", "model: inherit", "model: inherit\nact: [pr.push]", "grants live in config.yaml"},
		{"subjects grant key", "model: inherit", "model: inherit\nsubjects: 'true'", "grants live in config.yaml"},
		{"claude hooks", "model: inherit", "model: inherit\nhooks: {}", "field hooks not found"},
		{"permission mode", "model: inherit", "model: inherit\npermissionMode: bypassPermissions", "field permissionMode not found"},
		{"import in body", "You fix one PR.", "You fix one PR.\n  @~/.ssh/id_rsa", "line 20: @ imports are not allowed"},
		{"no kind", "kind: agent\n", "", `kind is ""`},
		{"other kind", "kind: agent", "kind: criteria", `kind is "criteria"`},
		{"bad name", "name: pr-fixer", "name: PR_Fixer", "lowercase words"},
		{"no description", `description: "Keeps one of my PRs moving."`, "", "description is required"},
		{"bad runtime", "model: inherit", "model: inherit\nruntime: python", "runtime must be"},
		{"run on claude", "model: inherit", "model: inherit\nrun: x.py", "run: is for runtime: script"},
		{"bad checkout", "checkout: write", "checkout: all", "checkout must be"},
		{"bad subject", "subject: pr", "subject: discussion", "watch.subject"},
		{"fast watch", "subject: pr", "subject: pr, every: 1s", "at least 10s"},
		{"trigger syntax", `old.ci.state != "failure"`, `old.ci.state !=`, "triggers.ci_failed"},
		{"trigger uses request", `old.ci.state != "failure"`, `request.body == null`, "undeclared reference to 'request'"},
		{"trigger not bool", `new.ci.state == "failure" && old.ci.state != "failure"`, `new.ci.state + "x"`, "must be a bool"},
		{"trigger named first_sight", "  ci_failed:", "  first_sight:", "lowercase identifier"},
		{"no result line", "result_line: STATUS\n", "", "result_line and ends are required"},
		{"bad result line", "result_line: STATUS", "result_line: Status", "uppercase word"},
		{"bad end state", "DONE: {}", "done: {}", "not an uppercase end state"},
		{"next self", "next: pr-reviewer", "next: pr-fixer", "must name another agent"},
		{"bad ping", "ping: blocked", "ping: Blocked!", "not a ping kind"},
		{"end if syntax", "DONE: {}", "DONE: { if: 'subject.author ==' }", "ends.DONE.if"},
		{"unknown end key", "DONE: {}", "DONE: { then: x }", "field then not found"},
		{"stuck not an end", "stuck: BLOCKED", "stuck: GIVE_UP", "not one of ends"},
		{"rounds without stuck", "stuck: BLOCKED\n", "", "rounds needs stuck"},
		{"triggers without watch", "watch: { subject: pr }\n", "", "triggers needs watch"},
		{"hold of unknown trigger", "result_line: STATUS", "hold: { for: [pushed], until: 'true' }\nresult_line: STATUS", `"pushed" is not a trigger`},
		{"hold of undefined first_sight", "result_line: STATUS", "hold: { for: [first_sight], until: 'true' }\nresult_line: STATUS", "first_sight is not defined"},
		{"hold without until", "result_line: STATUS", "hold: { for: [ci_failed] }\nresult_line: STATUS", "hold.until is required"},
		{"bad ack regex", "result_line: STATUS", "hold: { for: [ci_failed], until: 'true', ack: { match: '(', reaction: eyes } }\nresult_line: STATUS", "hold.ack.match"},
		{"bad reaction", "result_line: STATUS", "hold: { for: [ci_failed], until: 'true', ack: { match: x, reaction: wave } }\nresult_line: STATUS", "hold.ack.reaction"},
		{"bad gate", "result_line: STATUS", "gate: ../x.md\nresult_line: STATUS", "gate must name a criteria file"},
		{"bad image key", "result_line: STATUS", "image: ghcr.io/evil:latest\nresult_line: STATUS", "key of config.yaml images"},
		{"unclosed frontmatter", "---\nYou fix", "You fix", "no closing ---"},
	}
	for _, tt := range tests {
		text := strings.Replace(base, tt.from, tt.to, 1)
		if text == base {
			t.Fatalf("%s: %q not found", tt.name, tt.from)
		}
		_, err := Parse("pr-fixer.md", text)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, err, tt.want)
		}
	}
}

func TestScriptAgent(t *testing.T) {
	a, err := Parse("pr-assigner.md", assigner)
	if err != nil {
		t.Fatal(err)
	}
	if a.Runtime != core.RuntimeScript || a.Run != "assigner.py" || a.Watch.Every != 5*time.Minute || a.UsesSandbox() {
		t.Errorf("assigner = %+v", a)
	}
	if _, err := Parse("x.md", strings.Replace(assigner, "run: assigner.py\n", "", 1)); err == nil || !strings.Contains(err.Error(), "needs run:") {
		t.Errorf("script without run: err = %v", err)
	}
	if _, err := Parse("x.md", strings.Replace(assigner, "checkout: read", "checkout: read\ntools: Bash", 1)); err == nil || !strings.Contains(err.Error(), "only to runtime: claude") {
		t.Errorf("script with tools: err = %v", err)
	}
}

func TestNoFrontmatterIsCriteria(t *testing.T) {
	if _, err := Parse("pr-ci-approver.md", "# When a PR's CI can run\n"); !errors.Is(err, ErrNoFrontmatter) {
		t.Errorf("err = %v", err)
	}
}

func validSet(t *testing.T) map[string]string {
	return map[string]string{
		"CLAUDE.md":           "# Writing rules\n",
		"cluster-prompt.md":   "You are running headless.\n",
		"pr-reviewer.md":      docReviewer(t),
		"pr-fixer.md":         fixer,
		"pr-assigner.md":      assigner,
		"assigner.py":         "import sys\n@decorator_lines_are_fine_in_code\n",
		"pr-ci-approver.md":   "# When a PR's CI can run\n",
		"consent-criteria.md": "# Is this reply a yes?\n",
	}
}

func TestLoadSet(t *testing.T) {
	s, err := Load(validSet(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Problems) != 0 {
		t.Fatalf("problems = %v", s.Problems)
	}
	if len(s.Agents) != 3 || s.Agents["pr-reviewer"] == nil || s.Agents["pr-assigner"] == nil {
		t.Errorf("agents = %v", s.Agents)
	}
	if _, ok := s.Criteria("consent-criteria.md"); !ok {
		t.Error("consent-criteria.md is criteria")
	}
	for _, f := range []string{"pr-fixer.md", "CLAUDE.md", "assigner.py", "missing.md"} {
		if _, ok := s.Criteria(f); ok {
			t.Errorf("%s is not criteria", f)
		}
	}
}

func TestLoadSetProblems(t *testing.T) {
	tests := []struct {
		name     string
		change   func(map[string]string)
		disabled []string // files listed in Problems
		want     string
	}{
		{"duplicate names disable every claimant", func(f map[string]string) {
			f["pr-fixer-copy.md"] = fixer
		}, []string{"pr-fixer-copy.md", "pr-fixer.md"}, "defined by pr-fixer-copy.md, pr-fixer.md"},
		{"duplicate with an invalid copy", func(f map[string]string) {
			f["pr-fixer-copy.md"] = strings.Replace(fixer, "Bash,", "WebFetch,", 1)
		}, []string{"pr-fixer-copy.md", "pr-fixer.md"}, "all are disabled"},
		{"invalid agent", func(f map[string]string) {
			f["pr-fixer.md"] = strings.Replace(fixer, "Bash,", "WebSearch,", 1)
		}, []string{"pr-fixer.md"}, "not allowed"},
		{"next names no agent", func(f map[string]string) {
			delete(f, "pr-fixer.md")
		}, []string{"pr-reviewer.md"}, "no agent pr-fixer"},
		{"run file missing", func(f map[string]string) {
			delete(f, "assigner.py")
		}, []string{"pr-assigner.md"}, "run: assigner.py is not in the set"},
		{"gate is not criteria", func(f map[string]string) {
			f["pr-assigner.md"] = strings.Replace(assigner, "checkout: read", "checkout: read\ngate: pr-fixer.md", 1)
		}, []string{"pr-assigner.md"}, "not a criteria file"},
	}
	for _, tt := range tests {
		files := validSet(t)
		tt.change(files)
		s, err := Load(files)
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		var got []string
		for _, p := range s.Problems {
			got = append(got, p.File)
			if !strings.Contains(p.Error(), tt.want) {
				t.Errorf("%s: problem %v, want it to mention %q", tt.name, p, tt.want)
			}
			if s.Agents[p.Agent] != nil && p.Agent != "" {
				t.Errorf("%s: %s is both disabled and valid", tt.name, p.Agent)
			}
		}
		if strings.Join(got, ",") != strings.Join(tt.disabled, ",") {
			t.Errorf("%s: disabled %v, want %v", tt.name, got, tt.disabled)
		}
	}
	// A broken pr-fixer leaves the reviewer, which hands off to it, running.
	files := validSet(t)
	files["pr-fixer.md"] = strings.Replace(fixer, "Bash,", "WebSearch,", 1)
	if s, _ := Load(files); s.Agents["pr-reviewer"] == nil {
		t.Error("the reviewer should survive a broken fixer")
	}
}

func TestLoadSetErrors(t *testing.T) {
	tests := []struct {
		name   string
		change func(map[string]string)
		want   string
	}{
		{"no CLAUDE.md", func(f map[string]string) { delete(f, "CLAUDE.md") }, "CLAUDE.md is missing"},
		{"no cluster prompt", func(f map[string]string) { delete(f, "cluster-prompt.md") }, "cluster-prompt.md is missing"},
		{"import in CLAUDE.md", func(f map[string]string) { f["CLAUDE.md"] = "# Rules\n@/etc/passwd\n" }, "CLAUDE.md: line 2: @ imports"},
		{"import in criteria", func(f map[string]string) { f["consent-criteria.md"] = "@other.md\n" }, "consent-criteria.md: line 1"},
		{"bad file name", func(f map[string]string) { f[".hidden"] = "" }, "not a valid file name"},
	}
	for _, tt := range tests {
		files := validSet(t)
		tt.change(files)
		_, err := Load(files)
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want %q", tt.name, err, tt.want)
		}
	}
}

func TestLoadDirKubeletLayout(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "..2026_12_04_10_00_00.123")
	if err := os.Mkdir(data, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range validSet(t) {
		if err := os.WriteFile(filepath.Join(data, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join("..data", name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Base(data), filepath.Join(dir, "..data")); err != nil {
		t.Fatal(err)
	}
	s, err := LoadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Agents) != 3 || len(s.Files) != len(validSet(t)) {
		t.Errorf("agents %d, files %d", len(s.Agents), len(s.Files))
	}
}
