package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/agentfile"
)

// fakeClaude records its env, argv, cwd, and token file in $FAKE_LOG, then prints
// a stream-json transcript ending in $FAKE_RESULT. FAKE_MODE=sleep hangs with a
// grandchild; noresult ends without a result event.
const fakeClaude = `#!/bin/sh
env > "$FAKE_LOG/env"
printf '%s\0' "$@" > "$FAKE_LOG/argv"
pwd > "$FAKE_LOG/cwd"
cat "$JINGLES_RUN_TOKEN_FILE" > "$FAKE_LOG/token"
echo '{"type":"system","subtype":"init"}'
echo 'not json'
case "$FAKE_MODE" in
sleep) sleep 30 & echo $! > "$FAKE_LOG/grandchild"; wait; exit 0;;
noresult) exit 0;;
esac
printf '{"type":"result","subtype":"success","total_cost_usd":1.25,"result":"%s"}\n' "$FAKE_RESULT"
exit "${FAKE_EXIT:-0}"
`

const clusterPrompt = "Run on the cluster. `$$JINGLES_WORKTREE` is `$JINGLES_WORKTREE`; the run dir is `$JINGLES_RUN_DIR`.\n" +
	"Your grant:\n$JINGLES_GRANT\nHelpers: $JINGLES_HELPERS. $UNKNOWN stays.\n"

type agentRunFixture struct {
	m     testMirror
	run   *AgentRun
	log   string // the fake claude's records
	agent *agentfile.Agent
}

func newAgentRun(t *testing.T, tools, checkout string, env ...string) *agentRunFixture {
	t.Helper()
	m := newTestMirror(t)
	root := filepath.Dir(m.data)
	agents := filepath.Join(root, "agents")
	writeFile(t, filepath.Join(agents, agentfile.ClaudeMD), "Be careful.\n")
	writeFile(t, filepath.Join(agents, agentfile.ClusterPrompt), clusterPrompt)
	text := agentText("pr-test", tools, checkout)
	writeFile(t, filepath.Join(agents, "pr-test.md"), text)
	writeFile(t, filepath.Join(agents, "checker.sh"), "#!/bin/sh\n"+
		"echo working; echo to-stderr >&2\n"+
		"test -r \"$JINGLES_RUN_TOKEN_FILE\" || exit 9\n"+
		"echo \"$ANTHROPIC_BASE_URL $JINGLES_MIRROR $PWD\"\n"+
		"echo \"${SCRIPT_LAST:-STATUS: DONE (ok)}\"\n"+
		"exit \"${SCRIPT_EXIT:-0}\"\n")
	writeFile(t, filepath.Join(agents, "pr-script.md"), "---\nkind: agent\nname: pr-script\nruntime: script\nrun: checker.sh\n"+
		"checkout: "+checkout+"\nresult_line: STATUS\nends:\n  DONE: {}\n---\nCriteria.\n")
	claude := filepath.Join(root, "bin", "claude")
	writeFile(t, claude, fakeClaude)
	os.Chmod(claude, 0o755)
	log := filepath.Join(root, "log")
	os.MkdirAll(log, 0o755)
	token := filepath.Join(root, "token", "token") // a Secret volume in the pod
	writeFile(t, token, "run-test")
	os.Chmod(token, 0o400)
	runDir := filepath.Join(m.data, "runs", "5")
	a, err := agentfile.Parse("pr-test.md", text, nil)
	if err != nil {
		t.Fatal(err)
	}
	return &agentRunFixture{m: m, log: log, agent: a, run: &AgentRun{
		Config: testConfig(t, m.data),
		Context: core.RunContext{
			RunID: 5, Agent: "pr-test", Subject: adaptertest.Key(adaptertest.KindItem, testRepo+"#7"),
			Kind: adaptertest.KindItem, Trigger: "new_code", Version: m.head, Vars: map[string]string{"posting": "manual"},
			URL:   "https://github.com/" + testRepo + "/pull/7",
			Grant: "read: pr.read\nact: pr.review (max 1)",
		},
		ContextFile: filepath.Join(runDir, core.RunContextFile),
		RunDir:      runDir,
		AgentsDir:   agents,
		WorktreeDir: WorktreeDir(m.data, testRepo, 7),
		Mirror:      m.mirror,
		CheckoutRef: "refs/pull/7/head",
		Home:        filepath.Join(root, "home"),
		TokenFile:   token,
		ProxyURL:    "http://proxy.test",
		SandboxURL:  "http://sandbox.test",
		BaseEnv: append([]string{
			"PATH=/usr/bin:/bin", "FAKE_LOG=" + log,
			"ACME_TOKEN=acme-test", "ACME_SECRET=acme-secret-test", "ACME_API_KEY=acme-key-test", "LITELLM_KEY=llm-test",
			"JINGLES_RUN_TOKEN=run-test", "FAKE_RESULT=Review posted.\\n**VERDICT: READY (clean)**",
		}, env...),
		Claude:  claude,
		Timeout: 20 * time.Second,
	}}
}

func (f *agentRunFixture) read(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.log, name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func (f *agentRunFixture) env(t *testing.T) map[string]string {
	env := map[string]string{}
	for _, line := range strings.Split(f.read(t, "env"), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			env[k] = v
		}
	}
	return env
}

func (f *agentRunFixture) argv(t *testing.T) []string {
	return strings.Split(strings.TrimSuffix(f.read(t, "argv"), "\x00"), "\x00")
}

func argAfter(argv []string, flag string) string {
	for i, a := range argv {
		if a == flag && i+1 < len(argv) {
			return argv[i+1]
		}
	}
	return ""
}

func TestAgentRunEndToEnd(t *testing.T) {
	f := newAgentRun(t, "Bash, Read, Grep, Glob, Write", "read")
	res := f.run.Run(context.Background())
	want := core.RunResult{ResultLine: "VERDICT: READY (clean)", EndState: "READY", Detail: "clean", CostUSD: 1.25}
	if res != want {
		t.Fatalf("result = %+v, want %+v", res, want)
	}

	// The transcript lands in the run dir, whole.
	transcript, err := os.ReadFile(filepath.Join(f.run.RunDir, core.TranscriptFile))
	if err != nil || bytes.Count(transcript, []byte("\n")) != 3 || !bytes.Contains(transcript, []byte("total_cost_usd")) {
		t.Errorf("transcript = %q, %v", transcript, err)
	}

	// claude's env holds no token, only the token file's path.
	env := f.env(t)
	for _, k := range []string{"ACME_TOKEN", "ACME_SECRET", "ACME_API_KEY", "LITELLM_KEY", "JINGLES_RUN_TOKEN"} {
		if _, ok := env[k]; ok {
			t.Errorf("claude's env has %s", k)
		}
	}
	for k, v := range env {
		for _, secret := range []string{"acme-test", "acme-secret-test", "acme-key-test", "llm-test", "run-test"} {
			if strings.Contains(v, secret) {
				t.Errorf("claude's env %s holds a secret", k)
			}
		}
	}
	for k, v := range map[string]string{
		"ANTHROPIC_BASE_URL": "http://127.0.0.1:4000", "ANTHROPIC_AUTH_TOKEN": "jingles-sidecar",
		"ANTHROPIC_MODEL": "opus-internal", "ANTHROPIC_DEFAULT_HAIKU_MODEL": "opus-internal",
		core.EnvWorktree: f.run.WorktreeDir, core.EnvRunDir: f.run.RunDir, core.EnvProxyURL: "http://proxy.test",
		core.EnvSandboxURL: "http://sandbox.test", core.EnvCheckoutSource: f.m.mirror, core.EnvStartHead: f.m.head,
		core.EnvCheckout: "read", "HOME": f.run.Home,
	} {
		if env[k] != v {
			t.Errorf("env %s = %q, want %q", k, env[k], v)
		}
	}
	// The helpers find the token through the file, as the pod mounted it.
	if env[core.EnvTokenFile] != f.run.TokenFile || f.read(t, "token") != "run-test" {
		t.Errorf("token file %s holds %q", env[core.EnvTokenFile], f.read(t, "token"))
	}
	secrets := filepath.Dir(f.run.TokenFile)
	if got := strings.TrimSpace(f.read(t, "cwd")); got != f.run.WorktreeDir {
		t.Errorf("cwd = %s", got)
	}

	argv := f.argv(t)
	if argv[0] != "-p" || !strings.Contains(argv[1], "https://github.com/"+testRepo+"/pull/7") || argv[2] != "--agent" || argv[3] != "pr-test" {
		t.Errorf("argv = %q", argv[:4])
	}
	for flag, v := range map[string]string{"--output-format": "stream-json", "--permission-mode": "dontAsk",
		"--permission-prompts": "none", "--setting-sources": "user"} {
		if argAfter(argv, flag) != v {
			t.Errorf("%s = %q", flag, argAfter(argv, flag))
		}
	}
	for _, a := range argv {
		if strings.Contains(strings.ToLower(a), "bypass") {
			t.Errorf("argv has %q", a)
		}
	}
	var settings Settings
	b, err := os.ReadFile(argAfter(argv, "--settings"))
	if err != nil || json.Unmarshal(b, &settings) != nil {
		t.Fatalf("settings: %v", err)
	}
	if settings.Model != "opus-internal" || settings.Permissions.DefaultMode != "dontAsk" ||
		settings.Permissions.Allow[0] != "Read(/"+f.run.WorktreeDir+"/**)" ||
		!strings.Contains(string(b), "Read(/"+secrets+"/**)") {
		t.Errorf("settings = %s", b)
	}

	prompt := argAfter(argv, "--append-system-prompt")
	for _, want := range []string{"`$JINGLES_WORKTREE` is `" + f.run.WorktreeDir + "`", "act: pr.review (max 1)",
		"jingles-gh-get, jingles-gh, jingles-git, sandbox-run.", "$UNKNOWN stays", f.run.RunDir} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q:\n%s", want, prompt)
		}
	}

	home := filepath.Join(f.run.Home, ".claude")
	if b, _ := os.ReadFile(filepath.Join(home, "agents", "pr-test.md")); string(b) != f.agent.InstallForm() {
		t.Errorf("installed agent = %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(home, agentfile.ClaudeMD)); string(b) != "Be careful.\n" {
		t.Errorf("CLAUDE.md = %q", b)
	}
	if exists(filepath.Join(home, agentfile.ClusterPrompt)) || exists(filepath.Join(home, "agents", "pr-script.md")) {
		t.Error("installed more than the agent and CLAUDE.md")
	}
}

// The launcher's tools are on the agent's PATH first and in its permissions and
// prompt, and the names an adapter reports as secret never reach it.
func TestAgentRunToolsAndSecretEnv(t *testing.T) {
	f := newAgentRun(t, "Bash, Read, Grep, Glob, Write", "read", core.EnvSecretEnv+"=ACME_PASSWORD,OTHER", "ACME_PASSWORD=pw-test")
	f.run.Tools = []core.RunTool{{Name: "x-tool", Allow: []string{"Bash(x-tool get *)"}}}
	f.run.ToolsPath = "/opt/jingles/tools/x"
	if res := f.run.Run(context.Background()); res.Error != "" {
		t.Fatal(res.Error)
	}
	env := f.env(t)
	if env["PATH"] != "/opt/jingles/tools/x:/usr/bin:/bin" {
		t.Errorf("PATH = %q", env["PATH"])
	}
	if _, ok := env["ACME_PASSWORD"]; ok {
		t.Error("claude's env has ACME_PASSWORD")
	}
	argv := f.argv(t)
	b, err := os.ReadFile(argAfter(argv, "--settings"))
	if err != nil || !strings.Contains(string(b), `"Bash(x-tool get *)"`) {
		t.Errorf("settings = %s, %v", b, err)
	}
	if prompt := argAfter(argv, "--append-system-prompt"); !strings.Contains(prompt, "x-tool, jingles-gh-get, jingles-gh, jingles-git, sandbox-run.") {
		t.Errorf("prompt:\n%s", prompt)
	}
}

func TestAgentRunFailures(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		want core.RunResult
	}{
		{"exit 1", []string{"FAKE_EXIT=1"}, core.RunResult{ResultLine: "VERDICT: READY (clean)", EndState: "READY",
			Detail: "clean", CostUSD: 1.25, Error: "claude exited 1"}},
		{"no result line", []string{"FAKE_RESULT=All done."}, core.RunResult{CostUSD: 1.25,
			Error: "no valid VERDICT line in the final message"}},
		{"unknown state", []string{"FAKE_RESULT=VERDICT: MAYBE"}, core.RunResult{CostUSD: 1.25,
			Error: "no valid VERDICT line in the final message"}},
		{"no result event", []string{"FAKE_MODE=noresult"}, core.RunResult{Error: "no result event in the transcript"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgentRun(t, "Bash, Read", "read", tc.env...)
			if got := f.run.Run(context.Background()); got != tc.want {
				t.Errorf("result = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestAgentRunTimeoutKillsClaudeAndItsChildren(t *testing.T) {
	f := newAgentRun(t, "Bash, Read", "read", "FAKE_MODE=sleep")
	f.run.Timeout = 500 * time.Millisecond
	start := time.Now()
	res := f.run.Run(context.Background())
	if !strings.Contains(res.Error, "timed out after") || time.Since(start) > 10*time.Second {
		t.Fatalf("result = %+v after %s", res, time.Since(start))
	}
	pid, err := strconv.Atoi(strings.TrimSpace(f.read(t, "grandchild")))
	if err != nil {
		t.Fatal(err)
	}
	// init reaps the killed grandchild a moment later; until then its zombie answers kill(pid, 0).
	for deadline := time.Now().Add(2 * time.Second); syscall.Kill(pid, 0) == nil && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
	}
	if syscall.Kill(pid, 0) == nil {
		syscall.Kill(pid, syscall.SIGKILL)
		t.Error("claude's child outlived the timeout")
	}
}

func TestAgentRunStopsOnASignal(t *testing.T) {
	f := newAgentRun(t, "Bash, Read", "read", "FAKE_MODE=sleep")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(300*time.Millisecond, cancel)
	if res := f.run.Run(ctx); !strings.Contains(res.Error, "signal") {
		t.Errorf("result = %+v", res)
	}
}

func TestAgentRunSetupFailures(t *testing.T) {
	f := newAgentRun(t, "Bash, Read", "read")
	f.run.Context.Agent = "pr-none"
	if res := f.run.Run(context.Background()); !strings.Contains(res.Error, "no agent pr-none") {
		t.Errorf("unknown agent: %+v", res)
	}
	f = newAgentRun(t, "Bash, Read", "read")
	f.run.Context.Version = ""
	os.RemoveAll(f.m.mirror)
	if res := f.run.Run(context.Background()); !strings.Contains(res.Error, "preparing the worktree") {
		t.Errorf("no mirror: %+v", res)
	}
	if exists(filepath.Join(f.log, "argv")) {
		t.Error("claude ran after setup failed")
	}
}

func TestAgentRunTakesTheLaunchersModel(t *testing.T) {
	f := newAgentRun(t, "Bash, Read", "read")
	f.run.Model = "claude-sonnet-internal"
	if res := f.run.Run(context.Background()); res.Error != "" {
		t.Fatal(res.Error)
	}
	if got := f.env(t)["ANTHROPIC_MODEL"]; got != "claude-sonnet-internal" {
		t.Errorf("model = %q", got)
	}
}

func TestAgentRunWriteCheckout(t *testing.T) {
	f := newAgentRun(t, "Bash, Read, Edit, Write", "write")
	if res := f.run.Run(context.Background()); res.Error != "" {
		t.Fatal(res.Error)
	}
	env := f.env(t)
	if env[core.EnvCheckout] != "write" {
		t.Errorf("checkout = %q", env[core.EnvCheckout])
	}
	if got := gitT(t, f.run.WorktreeDir, "config", "--local", "user.name"); got != "jgchn" {
		t.Errorf("identity = %q", got)
	}
	if !strings.Contains(argAfter(f.argv(t), "--append-system-prompt"), "jingles-push") {
		t.Error("the prompt does not offer jingles-push")
	}
}

func TestAgentRunWithoutCheckout(t *testing.T) {
	f := newAgentRun(t, "Bash, Read, Write", "none")
	if res := f.run.Run(context.Background()); res.Error != "" {
		t.Fatal(res.Error)
	}
	env := f.env(t)
	if _, ok := env[core.EnvWorktree]; ok || exists(f.run.WorktreeDir) {
		t.Error("a run without checkout got a worktree")
	}
	if got := strings.TrimSpace(f.read(t, "cwd")); got != f.run.RunDir {
		t.Errorf("cwd = %s, want the run dir", got)
	}
	if prompt := argAfter(f.argv(t), "--append-system-prompt"); !strings.Contains(prompt, "`$JINGLES_WORKTREE` is `$JINGLES_WORKTREE`") {
		t.Errorf("unset worktree should stay as written: %s", prompt)
	}
}

func TestScriptRuntime(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  []string
		want core.RunResult
	}{
		{"done", nil, core.RunResult{ResultLine: "STATUS: DONE (ok)", EndState: "DONE", Detail: "ok"}},
		{"exit 3", []string{"SCRIPT_EXIT=3"}, core.RunResult{ResultLine: "STATUS: DONE (ok)", EndState: "DONE",
			Detail: "ok", Error: "checker.sh exited 3"}},
		{"bad last line", []string{"SCRIPT_LAST=finished"}, core.RunResult{
			Error: "the last line of checker.sh's output is not a valid STATUS line"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgentRun(t, "Read", "read", tc.env...)
			f.run.Context.Agent = "pr-script"
			if got := f.run.Run(context.Background()); got != tc.want {
				t.Errorf("result = %+v, want %+v", got, tc.want)
			}
			if exists(f.run.WorktreeDir) {
				t.Error("a script run got a worktree; scripts read the mirror")
			}
			out, _ := os.ReadFile(filepath.Join(f.run.RunDir, core.TranscriptFile))
			for _, want := range []string{"working\n", "to-stderr\n", "http://127.0.0.1:4000 " + f.m.mirror + " " + f.run.RunDir + "\n"} {
				if !strings.Contains(string(out), want) {
					t.Errorf("transcript lacks %q: %q", want, out)
				}
			}
			if exists(filepath.Join(f.log, "argv")) {
				t.Error("a script run started claude")
			}
		})
	}
}

func TestAgentRunMainAlwaysWritesTheResult(t *testing.T) {
	runDir := t.TempDir()
	t.Setenv(core.EnvRunDir, runDir)
	t.Setenv("JINGLES_CONFIG", filepath.Join(runDir, "missing.yaml"))
	if code := AgentRunMain(context.Background()); code != 1 {
		t.Errorf("exit = %d", code)
	}
	var res core.RunResult
	b, err := os.ReadFile(filepath.Join(runDir, core.ResultFile))
	if err != nil || json.Unmarshal(b, &res) != nil || !strings.Contains(res.Error, "missing.yaml") {
		t.Errorf("result.json = %s, %v", b, err)
	}
}
