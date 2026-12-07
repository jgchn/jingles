package runner

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/podkit"
)

// fakeSandbox is the sandbox API: it records requests and answers with respond.
func fakeSandbox(t *testing.T, respond func(w http.ResponseWriter)) *[]map[string]any {
	t.Helper()
	var reqs []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/exec" || r.Header.Get("Authorization") != "Bearer run-token-value" {
			http.Error(w, "bad request "+r.Method+" "+r.URL.Path, 400)
			return
		}
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(b, &body)
		reqs = append(reqs, body)
		respond(w)
	}))
	t.Cleanup(srv.Close)
	wt, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(wt, "sub", "dir"), 0o755)
	token := filepath.Join(t.TempDir(), "run-token")
	writeFile(t, token, "run-token-value\n")
	t.Setenv(core.EnvSandboxURL, srv.URL+"/")
	t.Setenv(core.EnvWorktree, wt)
	t.Setenv(core.EnvTokenFile, token)
	t.Chdir(filepath.Join(wt, "sub", "dir"))
	return &reqs
}

func answer(code int, output string, timedOut bool) func(w http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		json.NewEncoder(w).Encode(map[string]any{"exit_code": code, "output": output, "timed_out": timedOut})
	}
}

func TestSandboxRunSendsTheRequestAndPassesTheExitOn(t *testing.T) {
	reqs := fakeSandbox(t, answer(3, "FAIL: TestX\n", false))
	r := runMain(SandboxMain, "--timeout", "300", "go", "test", "./...")
	if r.code != 3 || r.stdout != "FAIL: TestX\n" || r.stderr != "" {
		t.Errorf("%+v", r)
	}
	want := map[string]any{"argv": []any{"go", "test", "./..."}, "cwd": "sub/dir", "timeout_s": float64(300)}
	if len(*reqs) != 1 || !reflect.DeepEqual((*reqs)[0], want) {
		t.Errorf("sent %v, want %v", *reqs, want)
	}
}

func TestSandboxRunTimeoutIsNullWhenUnset(t *testing.T) {
	reqs := fakeSandbox(t, answer(124, "partial", true))
	t.Chdir(os.Getenv(core.EnvWorktree))
	r := runMain(SandboxMain, "--", "make", "--timeout", "x")
	if r.code != 124 || !strings.Contains(r.stderr, "timed out") {
		t.Errorf("%+v", r)
	}
	want := map[string]any{"argv": []any{"make", "--timeout", "x"}, "cwd": ".", "timeout_s": nil}
	if !reflect.DeepEqual((*reqs)[0], want) {
		t.Errorf("sent %v", (*reqs)[0])
	}
}

func TestParseSandboxArgs(t *testing.T) {
	ten := 10
	for _, tc := range []struct {
		args    []string
		cmd     []string
		timeout *int
		bad     bool
	}{
		{args: []string{"go", "test"}, cmd: []string{"go", "test"}},
		{args: []string{"--timeout=10", "go"}, cmd: []string{"go"}, timeout: &ten},
		{args: []string{"--timeout", "10", "--", "go", "--timeout", "5"}, cmd: []string{"go", "--timeout", "5"}, timeout: &ten},
		{args: []string{"--", "--weird"}, cmd: []string{"--weird"}},
		{args: []string{}, bad: true},
		{args: []string{"--"}, bad: true},
		{args: []string{"--timeout"}, bad: true},
		{args: []string{"--timeout", "soon", "go"}, bad: true},
		{args: []string{"--timeout", "10"}, bad: true},
	} {
		cmd, timeout, err := ParseSandboxArgs(tc.args)
		if (err != nil) != tc.bad || !reflect.DeepEqual(cmd, tc.cmd) || !reflect.DeepEqual(timeout, tc.timeout) {
			t.Errorf("%v: %v %v %v", tc.args, cmd, timeout, err)
		}
	}
}

func TestSandboxRunErrors(t *testing.T) {
	reqs := fakeSandbox(t, func(w http.ResponseWriter) { http.Error(w, "cwd escapes the worktree", 400) })
	if r := runMain(SandboxMain, "ls"); r.code != SandboxErrorExit || !strings.Contains(r.stderr, "sandbox API returned 400: cwd escapes") {
		t.Errorf("400: %+v", r)
	}
	if r := runMain(SandboxMain); r.code != podkit.ExitUsage {
		t.Errorf("no command: %+v", r)
	}
	t.Chdir(t.TempDir())
	if r := runMain(SandboxMain, "ls"); r.code != SandboxErrorExit || !strings.Contains(r.stderr, "inside the worktree") {
		t.Errorf("outside the worktree: %+v", r)
	}
	t.Setenv(core.EnvTokenFile, "/nonexistent")
	if r := runMain(SandboxMain, "ls"); r.code != SandboxNoTokenExit {
		t.Errorf("no token: %+v", r)
	}
	t.Setenv(core.EnvTokenFile, "")
	t.Setenv("JINGLES_RUN_TOKEN", "env-token") // never read from the env
	if r := runMain(SandboxMain, "ls"); r.code != SandboxNoTokenExit {
		t.Errorf("token in env only: %+v", r)
	}
	if len(*reqs) != 1 {
		t.Errorf("sent %d requests", len(*reqs))
	}
}

func TestSandboxRunBadAnswers(t *testing.T) {
	fakeSandbox(t, func(w http.ResponseWriter) { io.WriteString(w, `{"output":"x"}`) })
	if r := runMain(SandboxMain, "ls"); r.code != SandboxErrorExit {
		t.Errorf("no exit_code: %+v", r)
	}
	t.Setenv(core.EnvSandboxURL, "http://127.0.0.1:1")
	if r := runMain(SandboxMain, "ls"); r.code != SandboxErrorExit || !strings.Contains(r.stderr, "request failed") {
		t.Errorf("unreachable: %+v", r)
	}
}
