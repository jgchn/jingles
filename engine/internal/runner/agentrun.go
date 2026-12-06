package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
)

// Every claude CLI flag lives here (verified against Claude Code 2.1.x).
var claudeFlags = []string{
	"--output-format", "stream-json",
	"--verbose", // required by stream-json in print mode
	// Deny every tool call not on the settings.json allowlist instead of prompting.
	"--permission-mode", PermissionMode,
	"--permission-prompts", "none",
	// Ignore the checkout's .claude/settings*.json (allow rules, hooks) and .mcp.json.
	"--setting-sources", "user",
	"--strict-mcp-config",
}

// claude reaches LiteLLM through the llm-proxy sidecar, which replaces this
// placeholder token with the real key.
const (
	sidecarURL   = "http://" + LLMProxyAddr
	sidecarToken = "jingles-sidecar" // not a secret
)

// DeadlineMargin leaves time to write ResultFile before the pod's deadline.
const DeadlineMargin = time.Minute

// AgentRun is one run of jingles-agent-run: everything it needs, gathered from the
// pod's environment by AgentRunFromEnv, so tests can build one directly.
type AgentRun struct {
	Config      *config.Config
	Context     core.RunContext
	ContextFile string // where Context was read from; the agent may read it
	RunDir      string
	AgentsDir   string // the mounted agents ConfigMap
	// WorktreeDir, Mirror, and CheckoutRef come from the subject's Workspace when
	// the agent checks out code: where a claude agent's worktree goes, the
	// read-only mirror, and the mirror's ref to check out.
	WorktreeDir string
	Mirror      string
	CheckoutRef string
	// Identity is who a write checkout's commits are authored as, as the
	// controller resolved it; zero means config.yaml's commit: or the owner.
	Identity   core.Identity
	Model      string // alias-translated; "" to pick it from config
	Home       string
	TokenFile  string // the run token, from the run's Secret; only the helpers read it
	ProxyURL   string
	SandboxURL string
	// Tools and ToolsPath are the adapters' tools the launcher gave the run
	// (core.EnvTools) and their directories, which go first on the children's
	// PATH (core.EnvToolsPath).
	Tools     []core.RunTool
	ToolsPath string
	BaseEnv   []string // the pod's env; secrets are removed before any child sees it
	Claude    string   // the claude binary
	Timeout   time.Duration
}

// AgentRunFromEnv reads the run from the pod's environment and config.yaml.
func AgentRunFromEnv() (*AgentRun, error) {
	cfg, err := config.Load("")
	if err != nil {
		return nil, err
	}
	vals, err := podkit.RequireEnv(core.EnvRunContext, core.EnvRunDir)
	if err != nil {
		return nil, err
	}
	r := &AgentRun{
		Config: cfg, ContextFile: vals[0], RunDir: vals[1],
		AgentsDir:   os.Getenv(core.EnvAgentsDir),
		WorktreeDir: os.Getenv(core.EnvWorktree),
		Mirror:      os.Getenv(core.EnvCheckoutSource),
		CheckoutRef: os.Getenv(core.EnvCheckoutRef),
		Identity:    core.Identity{Name: os.Getenv(core.EnvCommitName), Email: os.Getenv(core.EnvCommitEmail)},
		Model:       os.Getenv(core.EnvModel),
		Home:        os.Getenv("HOME"),
		TokenFile:   os.Getenv(core.EnvTokenFile),
		ProxyURL:    os.Getenv(core.EnvProxyURL),
		SandboxURL:  os.Getenv(core.EnvSandboxURL),
		ToolsPath:   os.Getenv(core.EnvToolsPath),
		BaseEnv:     os.Environ(),
		Claude:      "claude",
		Timeout:     max(cfg.Limits.AgentTimeout.D()-DeadlineMargin, time.Second),
	}
	b, err := os.ReadFile(r.ContextFile)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &r.Context); err != nil {
		return nil, fmt.Errorf("%s: %w", r.ContextFile, err)
	}
	if v := os.Getenv(core.EnvTools); v != "" {
		if err := json.Unmarshal([]byte(v), &r.Tools); err != nil {
			return nil, fmt.Errorf("$%s: %w", core.EnvTools, err)
		}
	}
	if r.AgentsDir == "" {
		r.AgentsDir = DefaultAgentsDir
	}
	if r.Home == "" {
		r.Home = "/tmp"
	}
	// Fail before the agent starts, not at its first call.
	if _, err := podkit.ReadToken(r.TokenFile); err != nil {
		return nil, fmt.Errorf("no run token ($%s): %w", core.EnvTokenFile, err)
	}
	return r, nil
}

// AgentRunMain is jingles-agent-run: it always writes ResultFile, even when setup
// fails, and returns 0 only when the run ended with a valid result.
func AgentRunMain(ctx context.Context) int {
	runDir := os.Getenv(core.EnvRunDir)
	if runDir == "" {
		runDir = filepath.Dir(os.Getenv(core.EnvRunContext))
	}
	res := func() (res core.RunResult) {
		defer func() {
			if p := recover(); p != nil {
				res = core.RunResult{Error: fmt.Sprintf("panic: %v", p)}
			}
		}()
		r, err := AgentRunFromEnv()
		if err != nil {
			return core.RunResult{Error: err.Error()}
		}
		return r.Run(ctx)
	}()
	if res.Error != "" {
		log.Printf("agent run failed: %s", res.Error) // no subject content: errors are ours
	}
	if err := WriteResult(runDir, res); err != nil {
		log.Printf("writing %s: %v", core.ResultFile, err)
		return 1
	}
	if res.Error != "" {
		return 1
	}
	return 0
}

// Run prepares the run, runs the agent, and returns how it ended. Errors are in
// the result, never returned, so the caller always has a result to write.
func (r *AgentRun) Run(ctx context.Context) core.RunResult {
	res, err := r.run(ctx)
	if err != nil {
		res.Error = err.Error()
	}
	return res
}

func (r *AgentRun) run(ctx context.Context) (core.RunResult, error) {
	set, err := agentfile.LoadDir(r.AgentsDir, nil)
	if err != nil {
		return core.RunResult{}, fmt.Errorf("agents %s: %w", r.AgentsDir, err)
	}
	a := set.Agents[r.Context.Agent]
	if a == nil {
		for _, p := range set.Problems {
			if p.Agent == r.Context.Agent {
				return core.RunResult{}, fmt.Errorf("agent %s is disabled: %v", r.Context.Agent, p)
			}
		}
		return core.RunResult{}, fmt.Errorf("no agent %s in %s", r.Context.Agent, r.AgentsDir)
	}
	if err := os.MkdirAll(r.RunDir, 0o755); err != nil {
		return core.RunResult{}, err
	}

	model := r.Model
	if model == "" {
		model = r.Config.ModelFor(a.Name, a.Model)
	}
	paths := Paths{RunDir: r.RunDir, DataDir: r.Config.Cluster.DataDir, TokenFile: r.TokenFile}
	env := map[string]string{
		"HOME":             r.Home,
		core.EnvRunContext: r.ContextFile,
		core.EnvRunDir:     r.RunDir,
		core.EnvProxyURL:   r.ProxyURL,
		core.EnvConnection: os.Getenv(core.EnvConnection),
		core.EnvSandboxURL: r.SandboxURL,
		core.EnvTokenFile:  r.TokenFile,
		core.EnvCheckout:   string(a.Checkout),
		// claude, and scripts that call the model, reach LiteLLM only through the sidecar.
		"ANTHROPIC_BASE_URL":             sidecarURL,
		"ANTHROPIC_AUTH_TOKEN":           sidecarToken,
		"ANTHROPIC_MODEL":                model,
		"ANTHROPIC_DEFAULT_OPUS_MODEL":   model,
		"ANTHROPIC_DEFAULT_SONNET_MODEL": model,
		"ANTHROPIC_DEFAULT_HAIKU_MODEL":  model,
	}
	if r.ToolsPath != "" {
		env["PATH"] = r.ToolsPath
		if base := lookupEnv(r.BaseEnv, "PATH"); base != "" {
			env["PATH"] += ":" + base
		}
	}
	if a.Checkout != core.CheckoutNone {
		if r.Mirror == "" {
			return core.RunResult{}, fmt.Errorf("the agent checks out code, but the pod has no mirror ($%s)", core.EnvCheckoutSource)
		}
		env[core.EnvCheckoutSource] = r.Mirror
	}
	if a.Runtime == core.RuntimeScript {
		// A script reads the mirror itself; it gets no worktree.
		return r.runScript(ctx, a, ChildEnv(r.BaseEnv, env))
	}
	cwd := r.RunDir
	if a.Checkout != core.CheckoutNone {
		if r.WorktreeDir == "" || r.CheckoutRef == "" {
			return core.RunResult{}, fmt.Errorf("the agent checks out code, but the pod has no worktree ($%s) or ref ($%s)", core.EnvWorktree, core.EnvCheckoutRef)
		}
		wt := Worktree{Mirror: r.Mirror, Dir: r.WorktreeDir, Ref: r.CheckoutRef, Requested: r.Context.Version}
		var id core.Identity
		if a.Checkout == core.CheckoutWrite {
			id = r.Config.CommitIdentity(&r.Identity)
		}
		start, err := wt.Prepare(id.Name, id.Email)
		if err != nil {
			return core.RunResult{}, fmt.Errorf("preparing the worktree: %w", err)
		}
		paths.Worktree, cwd = wt.Dir, wt.Dir
		env[core.EnvWorktree], env[core.EnvStartHead] = wt.Dir, start
	}
	return r.runClaude(ctx, set, a, model, paths, env, ChildEnv(r.BaseEnv, env), cwd)
}

// ChildEnv is base without any secret and without the keys of set, plus set.
// Secrets are the names isSecretEnv matches and those base's
// core.EnvSecretEnv lists. Where base repeats a key, the last one wins, as in
// exec.
func ChildEnv(base []string, set map[string]string) []string {
	extra := strings.Split(lookupEnv(base, core.EnvSecretEnv), ",")
	var out []string
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if _, ok := set[k]; !ok && !isSecretEnv(k) && !slices.Contains(extra, k) {
			out = append(out, kv)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(set)) {
		out = append(out, k+"="+set[k])
	}
	return out
}

// lookupEnv is key's last value in env, "" when unset.
func lookupEnv(env []string, key string) string {
	v := ""
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == key {
			v = val
		}
	}
	return v
}

// SubjectURL is where a person looks at the run's subject, or its key when it
// has no page.
func SubjectURL(c core.RunContext) string {
	if c.URL != "" {
		return c.URL
	}
	return c.Subject.String()
}

// PromptValues are the $NAMEs cluster-prompt.md may use. env holds the paths the
// run set for its children.
func (r *AgentRun) PromptValues(a *agentfile.Agent, env map[string]string) map[string]string {
	c := r.Context
	v := map[string]string{
		"JINGLES_AGENT":        a.Name,
		"JINGLES_SUBJECT":      c.Subject.String(),
		"JINGLES_SUBJECT_URL":  SubjectURL(c),
		"JINGLES_KIND":         string(c.Kind),
		"JINGLES_TRIGGER":      c.Trigger,
		"JINGLES_VERSION":      c.Version,
		"JINGLES_LAST_VERSION": c.LastVersion,
		"JINGLES_GRANT":        c.Grant,
		"JINGLES_CHECKOUT":     string(a.Checkout),
		"JINGLES_HELPERS":      strings.Join(Helpers(a, r.Tools), ", "),
	}
	for k, val := range c.Vars {
		v["JINGLES_"+strings.ToUpper(k)] = val
	}
	for _, k := range []string{core.EnvRunContext, core.EnvRunDir, core.EnvWorktree, core.EnvStartHead} {
		if env[k] != "" {
			v[k] = env[k]
		}
	}
	return v
}

// ClaudeArgv is claude's command line; prompt is the rendered cluster-prompt.md.
func ClaudeArgv(claude string, a *agentfile.Agent, task, settingsPath, prompt string) []string {
	argv := []string{claude, "-p", task, "--agent", a.Name}
	argv = append(argv, claudeFlags...)
	return append(argv, "--settings", settingsPath, "--append-system-prompt", prompt)
}

// installClaude puts the agent file (as claude --agent sees it), CLAUDE.md, and
// settings.json into ~/.claude; it returns settings.json's path.
func installClaude(home string, set *agentfile.Set, a *agentfile.Agent, s Settings) (string, error) {
	dir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(filepath.Join(dir, "agents"), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, "agents", a.Name+".md"), []byte(a.InstallForm()), 0o644); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, agentfile.ClaudeMD), []byte(set.Files[agentfile.ClaudeMD]), 0o644); err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "settings.json")
	return path, os.WriteFile(path, b, 0o644)
}

func (r *AgentRun) runClaude(ctx context.Context, set *agentfile.Set, a *agentfile.Agent, model string,
	paths Paths, env map[string]string, childEnv []string, cwd string) (core.RunResult, error) {
	d := r.Config.Models.Defaults
	settingsPath, err := installClaude(r.Home, set, a, RenderSettings(a, model, d.Disable1MContext, d.AutoCompact, paths, r.Tools))
	if err != nil {
		return core.RunResult{}, err
	}
	prompt := RenderPrompt(set.Files[agentfile.ClusterPrompt], r.PromptValues(a, env))
	task := fmt.Sprintf("Handle %s (trigger: %s)", SubjectURL(r.Context), r.Context.Trigger)
	argv := ClaudeArgv(r.Claude, a, task, settingsPath, prompt)

	// The transcript holds subject content, so it goes only to the run dir, never
	// to pod logs.
	transcript := filepath.Join(r.RunDir, core.TranscriptFile)
	out, err := os.Create(transcript)
	if err != nil {
		return core.RunResult{}, err
	}
	end := runChild(ctx, argv, childEnv, cwd, out, os.Stderr, r.Timeout)
	if err := out.Close(); err != nil {
		return core.RunResult{}, err
	}

	var res core.RunResult
	ev, err := lastResultEvent(transcript)
	if err != nil {
		return res, err
	}
	var line ResultLine
	found := false
	if ev != nil {
		if ev.TotalCostUSD != nil {
			res.CostUSD = *ev.TotalCostUSD
		}
		if line, found = ParseResultLine(ev.Result, a.ResultLine, a.EndStates()); found {
			res.ResultLine, res.EndState, res.Detail = line.Line, line.State, line.Detail
		}
	}
	switch {
	case end.err != nil:
		return res, fmt.Errorf("claude: %w", end.err)
	case end.code != 0:
		return res, fmt.Errorf("claude exited %d", end.code)
	case ev == nil:
		return res, errors.New("no result event in the transcript")
	case !found:
		return res, fmt.Errorf("no valid %s line in the final message", a.ResultLine)
	}
	return res, nil
}

// Shebang is the interpreter command line of a script's #! line. Scripts come
// from a ConfigMap, whose files are not executable, so the runner starts the
// interpreter itself, the way the kernel would: one optional argument, as is.
func Shebang(script string) ([]string, error) {
	first, _, _ := strings.Cut(script, "\n")
	rest, ok := strings.CutPrefix(first, "#!")
	rest = strings.TrimSpace(rest)
	if !ok || rest == "" {
		return nil, errors.New("a script must start with a #! line naming its interpreter")
	}
	interp, arg, _ := strings.Cut(rest, " ")
	if arg = strings.TrimSpace(arg); arg != "" {
		return []string{interp, arg}, nil
	}
	return []string{interp}, nil
}

// The script convention: the script's output goes to the transcript, and the last
// non-empty line of its stdout is its result line (checked against result_line
// and ends when the agent file declares them). It fails when it exits nonzero.
func (r *AgentRun) runScript(ctx context.Context, a *agentfile.Agent, childEnv []string) (core.RunResult, error) {
	path := filepath.Join(r.AgentsDir, a.Run)
	text, err := os.ReadFile(path)
	if err != nil {
		return core.RunResult{}, err
	}
	argv, err := Shebang(string(text))
	if err != nil {
		return core.RunResult{}, fmt.Errorf("%s: %w", a.Run, err)
	}
	argv = append(argv, path)

	out, err := os.Create(filepath.Join(r.RunDir, core.TranscriptFile))
	if err != nil {
		return core.RunResult{}, err
	}
	transcript := &lockedWriter{w: out}
	tail := &tailBuffer{max: 64 << 10}
	end := runChild(ctx, argv, childEnv, r.RunDir, io.MultiWriter(transcript, tail), transcript, r.Timeout)
	if err := out.Close(); err != nil {
		return core.RunResult{}, err
	}

	var res core.RunResult
	last := lastLine(tail.String())
	found := a.ResultLine == ""
	if a.ResultLine != "" {
		var line ResultLine
		if line, found = ParseResultLine(last, a.ResultLine, a.EndStates()); found {
			res.ResultLine, res.EndState, res.Detail = line.Line, line.State, line.Detail
		}
	}
	switch {
	case end.err != nil:
		return res, fmt.Errorf("%s: %w", a.Run, end.err)
	case end.code != 0:
		return res, fmt.Errorf("%s exited %d", a.Run, end.code)
	case !found:
		return res, fmt.Errorf("the last line of %s's output is not a valid %s line", a.Run, a.ResultLine)
	}
	return res, nil
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimRight(s, "\n\r\t "), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

// childEnd is how a child process ended. err is set when it did not end on its
// own: it could not start, timed out, or was stopped by a signal to agent-run.
type childEnd struct {
	code int
	err  error
}

// runChild runs argv in its own process group, so a timeout or a signal kills
// whatever the agent started too.
func runChild(ctx context.Context, argv, env []string, dir string, stdout, stderr io.Writer, timeout time.Duration) childEnd {
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(tctx, argv[0], argv[1:]...)
	cmd.Env, cmd.Dir = env, dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, stdout, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second // a grandchild may hold the output pipe open
	err := cmd.Run()
	switch {
	case ctx.Err() != nil:
		return childEnd{code: -1, err: errors.New("stopped: jingles-agent-run got a signal")}
	case errors.Is(tctx.Err(), context.DeadlineExceeded):
		return childEnd{code: -1, err: fmt.Errorf("timed out after %s", timeout)}
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return childEnd{code: 128 + int(ws.Signal()), err: fmt.Errorf("killed by %s", ws.Signal())}
		}
		return childEnd{code: ee.ExitCode()}
	}
	if err != nil {
		return childEnd{code: -1, err: err}
	}
	return childEnd{}
}

// lockedWriter lets a child's stdout and stderr share one file.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// tailBuffer keeps the last max bytes written to it.
type tailBuffer struct {
	max int
	buf bytes.Buffer
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.buf.Write(p)
	if over := t.buf.Len() - t.max; over > 0 {
		t.buf.Next(over)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string { return t.buf.String() }
