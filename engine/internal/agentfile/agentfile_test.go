package agentfile

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
)

// reviewer is the example reviewer (an adapter's enginetest checks the doc's
// copy) on the fake adapter.
const reviewer = `---
kind: agent
name: pr-reviewer
description: "Reviews one item and says what the author must act on. Ends with a VERDICT line."
model: inherit
tools: Bash, Read, Grep, Glob, Write
checkout: read
source:
  connection: fake
  kind: item
  every: 1m
triggers:
  new_code: old.version != new.version || old.state != new.state || old.draft != new.draft
  requested: new.last_requested_at > old.last_requested_at
  human: new.activity_at > old.activity_at
first_sight: new.version != last_version
hold:
  for: [new_code, first_sight]
  until: >
    new.ci.state == "success" ||
    (new.ci.state == "none" && held_for >= duration("5m"))
  ack:
    match: '(?i)\b(ptal|re-?review)\b'
    reaction: eyes
result_line: VERDICT
ends:
  CONTINUE: { next: pr-fixer, if: subject.author == me, do: fake.close }
  READY:
    ping: ready
    if: subject.author == me
    until: new.ci.state in ["success", "none"] && new.mergeable == "MERGEABLE"
  REJECT: { ping: rejected, if: subject.author == me, do: fake.close }
  CLOSED: {}
---

You review one PR.
`

const fixer = `---
kind: agent
name: pr-fixer
description: "Keeps one of my PRs moving."
model: inherit
tools: [Bash, Read, Grep, Glob, Edit, Write]
checkout: write
source: { connection: fake, kind: item }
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
source: { connection: fake, kind: item, every: 5m }
triggers:
  new_pr: old == null
---
# When a PR needs my review
`

func TestInstallForm(t *testing.T) {
	a, err := Parse("pr-reviewer.md", reviewer, testAdapters())
	if err != nil {
		t.Fatal(err)
	}
	got := a.InstallForm()
	head, body, err := splitFrontmatter(got)
	if err != nil {
		t.Fatal(err)
	}
	want := "name: pr-reviewer\n" +
		"description: Reviews one item and says what the author must act on. Ends with a VERDICT line.\n" +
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
		{"bad kind", "kind: item }", "kind: discussion }", "source.kind"},
		{"connection of no adapter", "connection: fake", "connection: gitlab", "source.connection gitlab is named after no adapter that reported"},
		{"no connection", "connection: fake, ", "", "source.connection must name a connection"},
		{"fast source", "kind: item }", "kind: item, every: 1s }", "at least 10s"},
		{"unknown source key", "kind: item }", "kind: item, cron: '0 8 * * *' }", "source.cron: a fake source takes no cron"},
		{"shorthand with a connection", "kind: item }", "kind: item, chime: hourly, zone: UTC }", "source.chime takes no connection"},
		{"shorthand with triggers", "source: { connection: fake, kind: item }", "source: { chime: hourly, zone: UTC }", "takes no triggers or first_sight"},
		{"shorthand option", "source: { connection: fake, kind: item }", "source: { chime: hourly, zone: UTC, at: noon }", "source: at: not an option of the chimes"},
		{"options without a source", "source: { connection: fake, kind: item }", "source: { tz: UTC }", "source.connection must name"},
		{"shorthand source as a connection", "connection: fake", "connection: chimes", "write source: { chime: ... }"},
		{"old watch key", "source: { connection: fake, kind: item }", "watch: { subject: pr }", "watch: is now source: { connection: <connection>, kind: item or note,"},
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
		{"unknown end action", "DONE: {}", "DONE: { do: fake.merge }", `ends.DONE.do: "fake.merge" is not an end action`},
		{"until without ping", "DONE: {}", "DONE: { until: 'true' }", "ends.DONE.until: holds back a ping"},
		{"after_close without ping", "DONE: {}", "DONE: { after_close: true }", "ends.DONE.after_close: sends a ping"},
		{"text without ping", "DONE: {}", "DONE: { text: hi }", "ends.DONE.text: is a ping's message"},
		{"unknown placeholder", "DONE: {}", "DONE: { ping: done, text: '{who} is done' }", "ends.DONE.text: {who} is not one of"},
		{"stuck not an end", "stuck: BLOCKED", "stuck: GIVE_UP", "not one of ends"},
		{"rounds without stuck", "stuck: BLOCKED\n", "", "rounds needs stuck"},
		{"triggers without source", "source: { connection: fake, kind: item }\n", "", "triggers needs source:"},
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
		_, err := Parse("pr-fixer.md", text, testAdapters())
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, err, tt.want)
		}
	}
}

// A run pod parses with no adapters, so any hold.ack.reaction passes there; the
// controller checks it against the source's adapter.
func TestReactionWithoutAdapters(t *testing.T) {
	text := strings.Replace(fixer, "result_line: STATUS", "hold: { for: [ci_failed], until: 'true', ack: { match: x, reaction: wave } }\nresult_line: STATUS", 1)
	a, err := Parse("pr-fixer.md", text, nil)
	if err != nil {
		t.Fatal(err)
	}
	if a.Hold.Ack.Reaction != "wave" {
		t.Errorf("reaction = %q", a.Hold.Ack.Reaction)
	}
	if _, err := Parse("pr-fixer.md", text, testAdapters()); err == nil || !strings.Contains(err.Error(), "hold.ack.reaction must be one of eyes +1") {
		t.Errorf("with adapters: err = %v", err)
	}
}

// A shorthand source is its adapter's options, as the adapter resolves them
// (the chimes keep them as written); the agent runs on each tick's first sight
// and needs no grant entry on the built-in. Without adapters (a run pod) the
// shape loads unchecked.
func TestShorthandSource(t *testing.T) {
	text := strings.Replace(fixer, "source: { connection: fake, kind: item }\ntriggers:\n  ci_failed: new.ci.state == \"failure\" && old.ci.state != \"failure\"\n",
		"source: { chime: '0 8 * * 1-5', zone: America/New_York, late: 2h }\n", 1)
	a, err := Parse("pr-fixer.md", text, testAdapters())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"chime": "0 8 * * 1-5", "zone": "America/New_York", "late": "2h"}
	if s := a.Source; s.Connection != "chimes" || s.Adapter != "chimes" || s.Kind != "tick" || s.Conn() != "" || !reflect.DeepEqual(s.Options, want) {
		t.Errorf("source is %+v", s)
	}
	if a.FirstSight.Source != "true" || len(a.Triggers) > 0 {
		t.Errorf("first_sight %q, triggers %v", a.FirstSight.Source, a.Triggers)
	}
	a, err = Parse("pr-fixer.md", text, nil)
	if err != nil {
		t.Fatalf("without adapters: %v", err)
	}
	if s := a.Source; s.Connection != "" || !reflect.DeepEqual(s.Options, want) || a.FirstSight.Source != "true" {
		t.Errorf("without adapters: source is %+v, first_sight %q", s, a.FirstSight.Source)
	}
}

// An end action is checked against the source when the file loads and against
// the grant at deploy, so an agent file cannot do what its grant does not allow.
func TestEndActionRules(t *testing.T) {
	text := strings.Replace(fixer, "DONE: {}", "DONE: { do: fake.close }", 1)
	a, err := Parse("pr-fixer.md", text, testAdapters())
	if err != nil {
		t.Fatal(err)
	}
	if err := a.CheckGrant(func(act string) bool { return act == "item.close" }); err != nil {
		t.Errorf("granted: %v", err)
	}
	err = a.CheckGrant(func(string) bool { return false })
	if err == nil || !strings.Contains(err.Error(), "ends.DONE.do: fake.close needs item.close") {
		t.Errorf("not granted: err = %v", err)
	}
	_, err = Parse("pr-fixer.md", strings.Replace(text, "kind: item }", "kind: note }", 1), testAdapters())
	if err == nil || !strings.Contains(err.Error(), "needs a source of kind item on a fake connection") {
		t.Errorf("on issues: err = %v", err)
	}
	// A second fake connection is a fake source too, without config.yaml.
	b, err := Parse("pr-fixer.md", strings.Replace(text, "connection: fake", "connection: fake-jgchn", 1), testAdapters())
	if err != nil || b.Source.Connection != "fake-jgchn" || b.Source.Adapter != "fake" {
		t.Errorf("fake-jgchn: %+v, %v", b, err)
	}
}

func TestScriptAgent(t *testing.T) {
	a, err := Parse("pr-assigner.md", assigner, testAdapters())
	if err != nil {
		t.Fatal(err)
	}
	if a.Runtime != core.RuntimeScript || a.Run != "assigner.py" || a.Source.Every != 5*time.Minute || a.UsesSandbox() {
		t.Errorf("assigner = %+v", a)
	}
	if _, err := Parse("x.md", strings.Replace(assigner, "run: assigner.py\n", "", 1), testAdapters()); err == nil || !strings.Contains(err.Error(), "needs run:") {
		t.Errorf("script without run: err = %v", err)
	}
	if _, err := Parse("x.md", strings.Replace(assigner, "checkout: read", "checkout: read\ntools: Bash", 1), testAdapters()); err == nil || !strings.Contains(err.Error(), "only to runtime: claude") {
		t.Errorf("script with tools: err = %v", err)
	}
}

func TestNoFrontmatterIsCriteria(t *testing.T) {
	if _, err := Parse("pr-ci-approver.md", "# When a PR's CI can run\n", testAdapters()); !errors.Is(err, ErrNoFrontmatter) {
		t.Errorf("err = %v", err)
	}
}

func validSet(t *testing.T) map[string]string {
	return map[string]string{
		"CLAUDE.md":           "# Writing rules\n",
		"cluster-prompt.md":   "You are running headless.\n",
		"pr-reviewer.md":      reviewer,
		"pr-fixer.md":         fixer,
		"pr-assigner.md":      assigner,
		"assigner.py":         "import sys\n@decorator_lines_are_fine_in_code\n",
		"pr-ci-approver.md":   "# When a PR's CI can run\n",
		"consent-criteria.md": "# Is this reply a yes?\n",
	}
}

func TestLoadSet(t *testing.T) {
	s, err := Load(validSet(t), testAdapters())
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
		{"source of an adapter that has not reported", func(f map[string]string) {
			f["pr-assigner.md"] = strings.Replace(assigner, "connection: fake", "connection: gitlab", 1)
		}, []string{"pr-assigner.md"}, "no adapter that reported"},
		{"gate is not criteria", func(f map[string]string) {
			f["pr-assigner.md"] = strings.Replace(assigner, "checkout: read", "checkout: read\ngate: pr-fixer.md", 1)
		}, []string{"pr-assigner.md"}, "not a criteria file"},
	}
	for _, tt := range tests {
		files := validSet(t)
		tt.change(files)
		s, err := Load(files, testAdapters())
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
	if s, _ := Load(files, testAdapters()); s.Agents["pr-reviewer"] == nil {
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
		_, err := Load(files, testAdapters())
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
	s, err := LoadDir(dir, testAdapters())
	if err != nil {
		t.Fatal(err)
	}
	if len(s.Agents) != 3 || len(s.Files) != len(validSet(t)) {
		t.Errorf("agents %d, files %d", len(s.Agents), len(s.Files))
	}
}

// CEL over old, new, and subject is checked against the source kind's schema
// when the file loads, so a field the kind lacks fails at deploy.
func TestSnapshotFieldsChecked(t *testing.T) {
	for _, tc := range []struct{ trigger, err string }{
		{`new.draft != old.draft`, ""},
		{`new.ci.state == "success" && subject.author == me`, ""},
		{`new.assignees.size() > 0`, `pr-fixer.md: triggers.ci_failed: CEL "new.assignees.size() > 0": new has no field assignees (it has activity_at,`},
		{`new.ci.colour == "red"`, `CEL "new.ci.colour == \"red\"": new.ci has no field colour (it has checks, state)`},
	} {
		files := validSet(t)
		files["pr-fixer.md"] = strings.Replace(fixer, `new.ci.state == "failure" && old.ci.state != "failure"`, tc.trigger, 1)
		s, err := Load(files, testAdapters())
		if err != nil {
			t.Fatal(err)
		}
		if i := slices.IndexFunc(s.Problems, func(p Problem) bool { return p.Agent == "pr-fixer" }); i >= 0 {
			err = s.Problems[i]
		}
		if tc.err == "" && err != nil || tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)) {
			t.Errorf("%s: err = %v, want %q", tc.trigger, err, tc.err)
		}
	}
}
