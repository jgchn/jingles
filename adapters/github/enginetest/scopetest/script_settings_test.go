package scopetest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapters/github/client"
	"github.com/jgchn/jingles/adapters/github/enginetest/shipped"
	"github.com/jgchn/jingles/adapters/github/ghcore"
	ghadapter "github.com/jgchn/jingles/adapters/github/github"
	"github.com/jgchn/jingles/engine/harness"
)

// The scripts read their settings from the context the engine writes, and see the
// shipped agent settings there: nothing to parse, and nothing to drift.
func TestScriptsReadTheEnginesSettings(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	const repo = "inference-sim/inference-sim"
	cfg, err := harness.ParseConfig(t, shipped.Config(t, "owner: jgchn\nconnections: { github: { adapter: github, scope: ["+repo+"] } }\nllm: { base_url: http://llm }\nimages: { agent: a, sandbox: s }\n"), ghadapter.Info(nil))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	subject := ghclient.Key("", ghcore.KindPR, repo, 10)
	ctx, _ := json.Marshal(core.RunContext{Kind: ghcore.KindPR, Subject: subject, Version: strings.Repeat("b", 40), Config: cfg.JSONValues("github")})
	ctxFile := write("context.json", string(ctx))
	token := write("token", "run-token")
	show := "import importlib.util, json, os, sys\n" +
		"spec = importlib.util.spec_from_file_location(sys.argv[1], sys.argv[2])\n" +
		"m = importlib.util.module_from_spec(spec); sys.modules[spec.name] = m; spec.loader.exec_module(m)\n" +
		"s = m.load_settings(m.run_env(dict(os.environ)).config)\n" +
		"print(json.dumps({k: str(v) for k, v in vars(s).items()}, sort_keys=True))"
	// Run as the image runs scripts (-I -S: no site, no environment paths), with a
	// run's environment.
	settings := func(name, file string) string {
		cmd := exec.Command("python3", "-I", "-S", "-c", show, name, filepath.Join(shipped.AgentsDir, file))
		cmd.Env = []string{
			"JINGLES_RUN_CONTEXT=" + ctxFile, "JINGLES_MIRROR=" + dir,
			"JINGLES_RUN_TOKEN_FILE=" + token, "JINGLES_PROXY_URL=http://127.0.0.1:1",
			"JINGLES_AGENTS_DIR=" + shipped.AgentsDir,
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("python3 %s: %v\n%s", file, err, stderr.String())
		}
		return strings.TrimSpace(stdout.String())
	}

	setting := func(key string) any {
		v, ok := cfg.Lookup("github", key)
		if !ok {
			t.Fatalf("no setting %s", key)
		}
		return v
	}
	var paths []string
	for _, p := range setting("assigner.sensitive_paths").([]any) {
		paths = append(paths, p.(string))
	}
	got := settings("assigner", "assigner.py")
	want, _ := json.Marshal(map[string]string{
		"owner": "jgchn", "repos": "('" + repo + "',)", "include_team_requests": "True",
		"max_diff_chars":  fmt.Sprint(setting("assigner.max_diff_chars")),
		"sensitive_paths": "('" + strings.Join(paths, "', '") + "')",
	})
	var x, y any
	if json.Unmarshal([]byte(got), &x) != nil || json.Unmarshal(want, &y) != nil || !reflect.DeepEqual(x, y) {
		t.Errorf("assigner settings = %s\nwant %s", got, want)
	}
	var ci map[string]string
	if err := json.Unmarshal([]byte(settings("ci_approver", "ci_approver.py")), &ci); err != nil {
		t.Fatal(err)
	}
	if ci["mode"] != setting("ci_approver.mode") || ci["min_account_age"] != "30 days, 0:00:00" ||
		ci["max_diff_chars"] != fmt.Sprint(setting("ci_approver.max_diff_chars")) {
		t.Errorf("CI approver settings = %v", ci)
	}
}
