package runner

import (
	"path/filepath"
	"slices"
	"strings"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/agentfile"
)

// claude runs with --permission-mode dontAsk, so any tool call no allow rule
// matches is denied instead of prompting, and deny wins over allow. Subject
// content is untrusted, so the agent gets no raw gh, git, or curl: an
// adapter's API goes through the tools the adapter ships (api-proxy with the
// run token), code through sandbox-run, and files saved as they came through
// jingles-save.
// In rules, "//" starts an absolute path, and Read rules also cover Grep and Glob.
// Claude Code checks the Write tool against Edit rules (a Write(path) rule never
// matches), so writable paths are Edit rules.

// PermissionMode is claude's --permission-mode and settings defaultMode.
const PermissionMode = "dontAsk"

var alwaysDeny = []string{
	"Read(//proc/**)",
	"Read(//etc/**)",
	"Read(//var/run/**)",
	"Read(//run/**)",
	"Read(//dev/shm/**)",
	"Bash(gh *)",
	"Bash(git *)",
	"Bash(curl *)",
	"Bash(wget *)",
	"WebFetch",
	"WebSearch",
}

// Under the data dir only the run dir and the worktree are allowed, so dontAsk
// denies the rest; these are denied outright because they matter most.
var dataDeny = []string{"*.db*", "mirrors/**", "claude-config/**", "weekly/**"}

// The agent home outside ~/.claude. deny wins over allow, so "all of ~ but
// ~/.claude" cannot be one rule; these are what claude and common tools write
// there, and dontAsk denies the rest.
var homeDeny = []string{
	".claude.json*", ".config/**", ".cache/**", ".local/**", ".npm/**", ".ssh/**",
	".gitconfig", ".git-credentials", ".netrc", ".bash_history",
}

// runDirFixed are the run dir's contract files: the controller and
// jingles-agent-run write them, never the agent's Write tool.
var runDirFixed = []string{core.RunContextFile, core.TranscriptFile, core.ResultFile, core.BundleFile}

// Paths are what the permission rules are about. Worktree is "" without a checkout.
type Paths struct {
	Worktree  string
	RunDir    string
	DataDir   string
	TokenFile string // the run token; its directory is denied too
}

// Permissions is settings.json's permissions block.
type Permissions struct {
	Allow                        []string `json:"allow"`
	Deny                         []string `json:"deny"`
	DefaultMode                  string   `json:"defaultMode"`
	DisableBypassPermissionsMode string   `json:"disableBypassPermissionsMode"`
}

func abs(p string) string { return "/" + filepath.Clean(p) }

// Tools are the Bash tools an agent may run, each with its allow rules: the
// ones its adapters ship, which the launcher passes in core.EnvTools already
// chosen by checkout and subject (reported), then the engine's own:
// sandbox-run with the sandbox and jingles-save with a write checkout. A
// reported rule that is not about its tool's name is dropped.
func Tools(a *agentfile.Agent, reported []core.RunTool) []core.RunTool {
	var out []core.RunTool
	seen := map[string]bool{}
	add := func(t core.RunTool) {
		if seen[t.Name] {
			return
		}
		seen[t.Name] = true
		var allow []string
		for _, r := range t.Allow {
			if rest, ok := strings.CutPrefix(r, "Bash("+t.Name); ok && strings.HasSuffix(rest, ")") && (rest == ")" || rest[0] == ' ') {
				allow = append(allow, r)
			}
		}
		if len(t.Allow) == 0 {
			allow = []string{"Bash(" + t.Name + " *)"}
		}
		out = append(out, core.RunTool{Name: t.Name, Allow: allow})
	}
	for _, t := range reported {
		add(t)
	}
	for _, name := range legacyHelpers(a.Checkout) {
		add(core.RunTool{Name: name})
	}
	if a.UsesSandbox() {
		add(core.RunTool{Name: "sandbox-run"})
	}
	if a.Checkout == core.CheckoutWrite {
		add(core.RunTool{Name: "jingles-save"})
	}
	return out
}

// legacyHelpers are the GitHub helpers the engine image still builds, until the
// GitHub adapter ships them as its tools.
//
// TEMPORARY (issue 54, task T4): T4 moves them to adapters/github and lists them
// in its Info.Tools (jingles-gh and jingles-gh-get always, jingles-git with a
// checkout, jingles-push with a write checkout); then delete this function and
// its call in Tools.
func legacyHelpers(c core.Checkout) []string {
	out := []string{"jingles-gh-get", "jingles-gh"}
	if c != core.CheckoutNone {
		out = append(out, "jingles-git")
	}
	if c == core.CheckoutWrite {
		out = append(out, "jingles-push")
	}
	return out
}

// Helpers are the names of the agent's Tools, for its prompt.
func Helpers(a *agentfile.Agent, reported []core.RunTool) []string {
	var out []string
	for _, t := range Tools(a, reported) {
		out = append(out, t.Name)
	}
	return out
}

// RenderPermissions renders allow rules from the agent's tools, by the table in
// agentfile: Bash runs only the agent's Tools; Read, Grep, and Glob see the worktree,
// the run dir, and ~/.claude; Write writes only the run dir; Edit edits the
// worktree, only with checkout: write. .git is never editable.
func RenderPermissions(a *agentfile.Agent, p Paths, reported []core.RunTool) Permissions {
	has := func(names ...string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return slices.Contains(a.Tools, n) })
	}
	wt := p.Worktree != "" && a.Checkout != core.CheckoutNone
	var allow []string
	if has("Read", "Grep", "Glob") {
		if wt {
			allow = append(allow, "Read("+abs(p.Worktree)+"/**)")
		}
		allow = append(allow, "Read("+abs(p.RunDir)+"/**)", "Read(~/.claude/**)")
	}
	if has("Bash") {
		for _, t := range Tools(a, reported) {
			allow = append(allow, t.Allow...)
		}
	}
	if has("Edit") && wt && a.Checkout == core.CheckoutWrite {
		allow = append(allow, "Edit("+abs(p.Worktree)+"/**)")
	}
	if has("Write") {
		allow = append(allow, "Edit("+abs(p.RunDir)+"/**)")
	}

	deny := slices.Clone(alwaysDeny)
	for _, d := range dataDeny {
		deny = append(deny, "Read("+abs(p.DataDir)+"/"+d+")")
	}
	if p.TokenFile != "" {
		dir := abs(filepath.Dir(p.TokenFile))
		deny = append(deny, "Read("+abs(p.TokenFile)+")", "Read("+dir+")", "Read("+dir+"/**)")
	}
	for _, h := range homeDeny {
		deny = append(deny, "Read(~/"+h+")")
	}
	if p.Worktree != "" {
		deny = append(deny, "Edit("+abs(p.Worktree)+"/.git)", "Edit("+abs(p.Worktree)+"/.git/**)")
	}
	for _, f := range runDirFixed {
		deny = append(deny, "Edit("+abs(filepath.Join(p.RunDir, f))+")")
	}
	return Permissions{
		Allow: allow, Deny: deny,
		DefaultMode: PermissionMode, DisableBypassPermissionsMode: "disable",
	}
}

// CommitAttribution replaces Claude Code's default Co-Authored-By trailer: repos
// such as inference-sim reject a Co-authored-by line naming a tool (prcheck X20)
// and want one Assisted-by line instead.
const CommitAttribution = "Assisted-by: Claude Code"

// Settings is settings.json.
type Settings struct {
	Model         string                  `json:"model"`
	Env           map[string]string       `json:"env"`
	ModelSettings map[string]ModelSetting `json:"modelSettings"`
	Attribution   Attribution             `json:"attribution"`
	Permissions   Permissions             `json:"permissions"`
}

type ModelSetting struct {
	AutoCompactWindow string `json:"autoCompactWindow"`
}

type Attribution struct {
	Commit string `json:"commit"`
	PR     string `json:"pr"`
}

// RenderSettings is settings.json for one claude run.
func RenderSettings(a *agentfile.Agent, model string, disable1M bool, autoCompact string, p Paths, reported []core.RunTool) Settings {
	env := map[string]string{}
	if disable1M {
		env["CLAUDE_CODE_DISABLE_1M_CONTEXT"] = "1"
	}
	return Settings{
		Model:         model,
		Env:           env,
		ModelSettings: map[string]ModelSetting{model: {AutoCompactWindow: autoCompact}},
		Attribution:   Attribution{Commit: CommitAttribution},
		Permissions:   RenderPermissions(a, p, reported),
	}
}
