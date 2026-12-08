package runner

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/agentfile"
)

// agentText is an agent file with the given tools and checkout.
func agentText(name, tools, checkout string) string {
	return "---\nkind: agent\nname: " + name + "\ndescription: \"A test agent.\"\nmodel: inherit\n" +
		"tools: " + tools + "\ncheckout: " + checkout + "\nresult_line: VERDICT\n" +
		"ends:\n  READY: {}\n  CONTINUE: {}\n---\nYou are a test agent.\n"
}

func parseAgent(t *testing.T, tools, checkout string) *agentfile.Agent {
	t.Helper()
	a, err := agentfile.Parse("a.md", agentText("pr-test", tools, checkout), nil)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

var testPaths = Paths{
	Worktree:  "/data/worktrees/" + testRepo + "/7",
	RunDir:    "/data/runs/5",
	DataDir:   "/data",
	TokenFile: "/var/run/jingles/token",
}

func reviewer(t *testing.T) *agentfile.Agent {
	return parseAgent(t, "Bash, Read, Grep, Glob, Write", "read")
}

func fixer(t *testing.T) *agentfile.Agent {
	return parseAgent(t, "Bash, Read, Grep, Glob, Edit, Write", "write")
}

func TestAllowIsExactlyTheHelpersAndScopedPaths(t *testing.T) {
	for _, tc := range []struct {
		name  string
		agent *agentfile.Agent
		want  []string
	}{
		{"reviewer", reviewer(t), []string{
			"Read(//data/worktrees/" + testRepo + "/7/**)",
			"Read(//data/runs/5/**)",
			"Read(~/.claude/**)",
			"Bash(sandbox-run *)",
			"Edit(//data/runs/5/**)",
		}},
		{"fixer", fixer(t), []string{
			"Read(//data/worktrees/" + testRepo + "/7/**)",
			"Read(//data/runs/5/**)",
			"Read(~/.claude/**)",
			"Bash(sandbox-run *)",
			"Bash(jingles-save *)",
			"Edit(//data/worktrees/" + testRepo + "/7/**)",
			"Edit(//data/runs/5/**)",
		}},
		// No checkout: no worktree, no sandbox.
		{"no checkout", parseAgent(t, "Bash, Read, Write", "none"), []string{
			"Read(//data/runs/5/**)",
			"Read(~/.claude/**)",
			"Edit(//data/runs/5/**)",
		}},
		// Only the listed tools get rules: no Bash, no Write, no Edit.
		{"read only", parseAgent(t, "Read, Grep", "read"), []string{
			"Read(//data/worktrees/" + testRepo + "/7/**)",
			"Read(//data/runs/5/**)",
			"Read(~/.claude/**)",
		}},
	} {
		p := testPaths
		if tc.agent.Checkout == "none" {
			p.Worktree = ""
		}
		if got := RenderPermissions(tc.agent, p, nil).Allow; !slices.Equal(got, tc.want) {
			t.Errorf("%s: allow =\n%s\nwant\n%s", tc.name, strings.Join(got, "\n"), strings.Join(tc.want, "\n"))
		}
	}
}

// An adapter's tools come first with their own rules; a rule about another
// command is dropped, and a name listed twice is listed once.
func TestReportedTools(t *testing.T) {
	reported := []core.RunTool{
		{Name: "x-tool", Allow: []string{"Bash(x-tool read *)", "Bash(rm -rf *)", "Bash(x-toolkit *)"}},
		{Name: "y-tool"},
		{Name: "x-tool", Allow: []string{"Bash(x-tool *)"}},
	}
	got := RenderPermissions(fixer(t), testPaths, reported).Allow
	var bash []string
	for _, r := range got {
		if strings.HasPrefix(r, "Bash(") {
			bash = append(bash, r)
		}
	}
	want := []string{"Bash(x-tool read *)", "Bash(y-tool *)", "Bash(sandbox-run *)", "Bash(jingles-save *)"}
	if !slices.Equal(bash, want) {
		t.Errorf("Bash rules\n%s\nwant\n%s", strings.Join(bash, "\n"), strings.Join(want, "\n"))
	}
	if h := Helpers(fixer(t), reported); !slices.Equal(h, []string{"x-tool", "y-tool", "sandbox-run", "jingles-save"}) {
		t.Errorf("helpers %v", h)
	}
}

func TestDenyCoversRawToolsAndSensitivePaths(t *testing.T) {
	perms := RenderPermissions(reviewer(t), testPaths, []core.RunTool{{Name: "x-tool", Files: []string{"x.out", "../escape"}}})
	for _, rule := range []string{
		"Read(//proc/**)",
		"Read(//etc/**)",
		"Read(//var/run/**)",
		"Read(//run/**)",
		"Read(//dev/shm/**)",
		"Read(//var/run/jingles/token)",
		"Read(//var/run/jingles)",
		"Read(//var/run/jingles/**)",
		"Read(~/.claude.json*)",
		"Read(~/.config/**)",
		"Read(//data/*.db*)",
		"Read(//data/adapters/**)",
		"Read(//data/claude-config/**)",
		"Bash(gh *)",
		"Bash(git *)",
		"Bash(curl *)",
		"Bash(wget *)",
		"WebFetch",
		"WebSearch",
		// The run dir's contract files are never the agent's to write.
		"Edit(//data/runs/5/run-context.json)",
		"Edit(//data/runs/5/transcript.jsonl)",
		"Edit(//data/runs/5/result.json)",
		// So are the files a tool writes there.
		"Edit(//data/runs/5/x.out)",
	} {
		if !slices.Contains(perms.Deny, rule) {
			t.Errorf("deny lacks %s", rule)
		}
	}
	for _, r := range perms.Deny {
		if strings.Contains(r, "escape") {
			t.Errorf("deny has %s; a tool's run file must be a base name", r)
		}
	}
	for _, r := range perms.Allow {
		if slices.Contains(perms.Deny, r) {
			t.Errorf("%s is both allowed and denied", r)
		}
	}
	for _, r := range perms.Deny {
		if strings.HasPrefix(r, "Read(~/.claude/") {
			t.Errorf("deny hides the agent config: %s", r)
		}
	}
}

func TestNoTokenPathIsReadable(t *testing.T) {
	p := testPaths
	p.TokenFile = "/secrets/run/token" // wherever the launcher mounts it
	for _, a := range []*agentfile.Agent{reviewer(t), fixer(t)} {
		perms := RenderPermissions(a, p, nil)
		for _, path := range []string{p.TokenFile, "/secrets/run", "/secrets/run/..token_data/token"} {
			if !slices.ContainsFunc(perms.Deny, func(r string) bool {
				return r == "Read(/"+path+")" || (strings.HasSuffix(r, "/**)") && strings.HasPrefix("Read(/"+path, strings.TrimSuffix(r, "**)")))
			}) {
				t.Errorf("%s is not denied to Read", path)
			}
		}
		for _, r := range perms.Allow {
			if strings.Contains(r, "/var/run") || strings.Contains(r, "/secrets") {
				t.Errorf("allow reaches a token: %s", r)
			}
		}
	}
}

func TestNoRawAllow(t *testing.T) {
	for _, a := range []*agentfile.Agent{reviewer(t), fixer(t)} {
		for _, r := range RenderPermissions(a, testPaths, nil).Allow {
			cmd, isBash := strings.CutPrefix(r, "Bash(")
			for _, raw := range []string{"gh ", "git ", "curl", "wget", "WebFetch", "Write"} {
				if strings.HasPrefix(r, raw) || (isBash && strings.HasPrefix(cmd, raw)) {
					t.Errorf("raw allow %s", r)
				}
			}
			if isBash && !slices.ContainsFunc(Helpers(a, nil), func(h string) bool { return cmd == h+" *)" }) {
				t.Errorf("Bash rule %s is not a helper", r)
			}
		}
	}
}

func TestWriteOnlyToTheRunDirAndEditOnlyWithAWriteCheckout(t *testing.T) {
	edits := func(a *agentfile.Agent) []string {
		var out []string
		for _, r := range RenderPermissions(a, testPaths, nil).Allow {
			if strings.HasPrefix(r, "Edit") || strings.HasPrefix(r, "Write") {
				out = append(out, r)
			}
		}
		return out
	}
	if got := edits(reviewer(t)); !slices.Equal(got, []string{"Edit(//data/runs/5/**)"}) {
		t.Errorf("reviewer writes %v", got)
	}
	if got := edits(fixer(t)); !slices.Equal(got, []string{"Edit(//data/worktrees/" + testRepo + "/7/**)", "Edit(//data/runs/5/**)"}) {
		t.Errorf("fixer writes %v", got)
	}
	// Edit without a write checkout never parses, so it never reaches the renderer.
	if _, err := agentfile.Parse("a.md", agentText("pr-test", "Edit", "read"), nil); err == nil {
		t.Error("Edit with checkout: read parsed")
	}
}

func TestGitDirIsNeverEditable(t *testing.T) {
	git := "//data/worktrees/" + testRepo + "/7/.git"
	r, f := RenderPermissions(reviewer(t), testPaths, nil), RenderPermissions(fixer(t), testPaths, nil)
	for _, perms := range []Permissions{r, f} {
		if !slices.Contains(perms.Deny, "Edit("+git+")") || !slices.Contains(perms.Deny, "Edit("+git+"/**)") {
			t.Errorf("deny lacks .git: %v", perms.Deny)
		}
	}
	if !slices.Equal(r.Deny, f.Deny) {
		t.Error("the reviewer and fixer should share one deny list")
	}
}

func TestRenderedSettingsNeverBypass(t *testing.T) {
	for _, a := range []*agentfile.Agent{reviewer(t), fixer(t), parseAgent(t, "Read", "none")} {
		s := RenderSettings(a, "m", true, "auto", testPaths, nil)
		b, _ := json.Marshal(s)
		text := strings.ReplaceAll(strings.ToLower(string(b)), "disablebypasspermissionsmode", "")
		if strings.Contains(text, "bypass") {
			t.Errorf("settings mention bypass: %s", b)
		}
		if s.Permissions.DefaultMode != "dontAsk" || s.Permissions.DisableBypassPermissionsMode != "disable" {
			t.Errorf("permissions = %+v", s.Permissions)
		}
		for _, r := range s.Permissions.Allow {
			if strings.Contains(r, " -X") || strings.Contains(r, "--method") {
				t.Errorf("allow %s", r)
			}
		}
	}
}

func TestRenderSettings(t *testing.T) {
	s := RenderSettings(reviewer(t), "m", true, "auto", testPaths, nil)
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	json.Unmarshal(b, &doc)
	want := map[string]any{
		"model":         "m",
		"env":           map[string]any{"CLAUDE_CODE_DISABLE_1M_CONTEXT": "1"},
		"modelSettings": map[string]any{"m": map[string]any{"autoCompactWindow": "auto"}},
		"attribution":   map[string]any{"commit": "Assisted-by: Claude Code", "pr": ""},
	}
	for k, v := range want {
		got, _ := json.Marshal(doc[k])
		exp, _ := json.Marshal(v)
		if string(got) != string(exp) {
			t.Errorf("%s = %s, want %s", k, got, exp)
		}
	}
	if s := RenderSettings(reviewer(t), "m", false, "auto", testPaths, nil); len(s.Env) != 0 {
		t.Errorf("env = %v without disable_1m_context", s.Env)
	}
	// A models.long_context run keeps its 1M window.
	if s := RenderSettings(reviewer(t), "m[1m]", true, "auto", testPaths, nil); len(s.Env) != 0 || s.Model != "m[1m]" {
		t.Errorf("a [1m] model: model %q, env %v", s.Model, s.Env)
	}
}
