package cutover

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

const agentsDir = "../../../config/agents"

// scriptProxy is api-proxy as one run of agent on subject sees it: the state API
// over the Go store, and GitHub reads of an open PR at head.
func scriptProxy(t *testing.T, st *store.Store, agent string, subject core.SubjectKey, head string) *httptest.Server {
	t.Helper()
	return scriptProxyD(t, st, agent, subject, head, true)
}

// scriptProxyD is scriptProxy with D's run 7 still held, or run once I approved it.
func scriptProxyD(t *testing.T, st *store.Store, agent string, subject core.SubjectKey, head string, heldD bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/state" && r.Method == http.MethodGet:
			var v json.RawMessage
			var err error
			if q := r.URL.Query(); q.Has("key") {
				v, _, err = st.GetScriptKey(ctx, agent, q.Get("key"))
			} else {
				v, _, err = st.GetScriptStateAt(ctx, agent, subject, q.Get("head"))
			}
			if errors.Is(err, store.ErrNotFound) {
				w.WriteHeader(http.StatusNotFound)
				w.Write([]byte(`{"message": "no state"}`))
				return
			}
			if err != nil {
				t.Error(err)
			}
			json.NewEncoder(w).Encode(map[string]any{"value": v})
		case r.URL.Path == "/state" && r.Method == http.MethodPut:
			var rec struct {
				Head  string          `json:"head"`
				Key   string          `json:"key"`
				Value json.RawMessage `json:"value"`
			}
			json.NewDecoder(r.Body).Decode(&rec)
			var err error
			if rec.Key != "" {
				err = st.PutScriptKey(ctx, agent, rec.Key, rec.Value, t0)
			} else {
				err = st.PutScriptState(ctx, agent, subject, rec.Head, rec.Value, t0)
			}
			if err != nil {
				t.Error(err)
			}
			w.Write([]byte(`{}`))
		case r.URL.Path == "/github/repos/"+subject.Repo+"/pulls/"+itoa(subject.Number):
			json.NewEncoder(w).Encode(map[string]any{
				"number": subject.Number, "state": "open", "user": map[string]any{"login": "bob"},
				"head": map[string]any{"sha": head}, "base": map[string]any{"ref": "main"},
			})
		case strings.HasSuffix(r.URL.Path, "/actions/runs/7"):
			conclusion := "action_required"
			if !heldD {
				conclusion = "success"
			}
			json.NewEncoder(w).Encode(map[string]any{"id": 7, "head_sha": headD, "conclusion": conclusion})
		case strings.HasSuffix(r.URL.Path, "/actions/runs") && r.URL.Query().Get("head_sha") == headD && heldD:
			// D's run is still held: the escalation stands.
			w.Write([]byte(`{"workflow_runs": [{"id": 7, "workflow_id": 1, "event": "pull_request", "conclusion": "action_required"}]}`))
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			w.Write([]byte(`{"workflow_runs": []}`)) // nothing held any more
		default:
			w.Write([]byte(`[]`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func itoa(n int) string { b, _ := json.Marshal(n); return string(b) }

// engineConfig is a config.yaml with every setting at the engine's default.
func engineConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte("owner: jgchn\nrepos: [" + repo + "]\nllm: { base_url: http://llm }\nimages: { agent: a, sandbox: s }\n"))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// runPython runs code under the image's way of running scripts (-I -S: no site,
// no environment paths) with a run's environment, and returns its stdout.
func runPython(t *testing.T, srv *httptest.Server, subject core.SubjectKey, head string, args ...string) string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	ctx, _ := json.Marshal(core.RunContext{Kind: core.KindPR, Subject: subject, HeadSHA: head, Config: engineConfig(t).JSONValues()})
	ctxFile := write("context.json", string(ctx))
	cmd := exec.Command("python3", append([]string{"-I", "-S"}, args...)...)
	cmd.Env = []string{
		"JINGLES_RUN_CONTEXT=" + ctxFile, "JINGLES_MIRROR=" + dir,
		"JINGLES_RUN_TOKEN_FILE=" + write("token", "run-token"), "JINGLES_PROXY_URL=" + srv.URL,
		"JINGLES_AGENTS_DIR=" + agentsDir,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("python3 %v: %v\n%s", args, err, stderr.String())
	}
	return strings.TrimSpace(stdout.String())
}

// The real scripts read what the import wrote: a rerun on an imported head says
// the same again, the email cache answers lookups, and the CI approver finds an
// earlier approved head through its index.
func TestScriptsReadImportedState(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	if _, err := os.Stat(filepath.Join(agentsDir, "assigner.py")); err != nil {
		t.Skip("the script agents are not in this checkout")
	}
	ctx := context.Background()
	p, err := ReadPython(ctx, pythonDB(t), true)
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "go.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, err := Apply(ctx, st, p, t0, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}

	srv := scriptProxy(t, st, Assigner, pr(10), headB)
	if got := runPython(t, srv, pr(10), headB, filepath.Join(agentsDir, "assigner.py")); got != "ASSIGNER: ASSIGN (I wrote it.)" {
		t.Errorf("assigner on its imported head: %q", got)
	}
	load := "import importlib.util, json, sys\n" +
		"spec = importlib.util.spec_from_file_location(sys.argv[1], sys.argv[2])\n" +
		"m = importlib.util.module_from_spec(spec); sys.modules[spec.name] = m; spec.loader.exec_module(m)\n" +
		"import os; proxy = m.Proxy.from_environ(dict(os.environ))\n"
	got := runPython(t, srv, pr(10), headB, "-c", load+"print(json.dumps(m.Cache(proxy, 'o/r').emails, sort_keys=True))",
		"assigner", filepath.Join(agentsDir, "assigner.py"))
	if got != `{"alice@example.com": "alice", "nobody@example.com": ""}` {
		t.Errorf("assigner email cache: %s", got)
	}

	srv = scriptProxy(t, st, CIApprover, pr(20), headD)
	if got := runPython(t, srv, pr(20), headD, filepath.Join(agentsDir, "ci_approver.py")); got !=
		"CI_APPROVER: NEEDS_LOOK (Needs your look: It edits CI. Concerns: curl in a test.)" {
		t.Errorf("CI approver on its imported head: %q", got)
	}
	// A new head: the newest earlier approved one is E, approved by me.
	got = runPython(t, srv, pr(20), headD, "-c", load+
		"index = proxy.state_get('') or {}\n"+
		"gh = m.GitHub(proxy, 'inference-sim/inference-sim', 20)\n"+
		"print(json.dumps(m.approved_head(proxy, gh, index['heads'], '"+headG+"'), sort_keys=True))",
		"ci_approver", filepath.Join(agentsDir, "ci_approver.py"))
	if want := `{"approved_by": "me", "head": "` + headE + `"}`; got != want {
		t.Errorf("CI approver's earlier approval: %s, want %s", got, want)
	}

	// I approve D's run on GitHub: released runs the script on the seeded head,
	// which records the approval for bob's later PRs.
	srv = scriptProxyD(t, st, CIApprover, pr(20), headD, false)
	if got := runPython(t, srv, pr(20), headD, filepath.Join(agentsDir, "ci_approver.py")); got !=
		"CI_APPROVER: NOT_CANDIDATE (Its CI was approved on GitHub.)" {
		t.Errorf("CI approver on its imported head once run: %q", got)
	}
	if v := value(t, st, CIApprover, pr(20), headD); v["approved_by"] != "other" {
		t.Errorf("CI approver #20 at D = %v, want approved by other", v)
	}
}

// The scripts read their settings from the context the engine writes, and see the
// engine's defaults there: nothing to parse, and nothing to drift.
func TestScriptsReadTheEnginesSettings(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is not installed")
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(srv.Close)
	show := "import importlib.util, json, os, sys\n" +
		"spec = importlib.util.spec_from_file_location(sys.argv[1], sys.argv[2])\n" +
		"m = importlib.util.module_from_spec(spec); sys.modules[spec.name] = m; spec.loader.exec_module(m)\n" +
		"s = m.load_settings(m.run_env(dict(os.environ)).config)\n" +
		"print(json.dumps({k: str(v) for k, v in vars(s).items()}, sort_keys=True))"
	cfg := engineConfig(t)
	got := runPython(t, srv, pr(10), headB, "-c", show, "assigner", filepath.Join(agentsDir, "assigner.py"))
	want, _ := json.Marshal(map[string]string{
		"owner": "jgchn", "repos": "('" + repo + "',)", "include_team_requests": "True",
		"max_diff_chars":  itoa(cfg.Assigner.MaxDiffChars),
		"sensitive_paths": "('" + strings.Join(cfg.Assigner.SensitivePaths, "', '") + "')",
	})
	if !jsonEqual(got, string(want)) {
		t.Errorf("assigner settings = %s\nwant %s", got, want)
	}
	got = runPython(t, srv, pr(10), headB, "-c", show, "ci_approver", filepath.Join(agentsDir, "ci_approver.py"))
	var ci map[string]string
	if err := json.Unmarshal([]byte(got), &ci); err != nil {
		t.Fatal(err)
	}
	if ci["mode"] != cfg.CIApprover.Mode || ci["min_account_age"] != "30 days, 0:00:00" ||
		ci["max_diff_chars"] != itoa(cfg.CIApprover.MaxDiffChars) {
		t.Errorf("CI approver settings = %v", ci)
	}
}

func jsonEqual(a, b string) bool {
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && reflect.DeepEqual(x, y)
}
