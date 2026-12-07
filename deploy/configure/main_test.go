package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/jgchn/jingles/engine/check"
)

// repoRoot is the repo, from this directory.
const repoRoot = "../.."

// What the repo's adapters and their deploy.yaml make, which the tests expect.
const (
	alertsSlackConn    = "slack-alerts"
	alertsSlackSecret  = "jingles-slack-alerts"
	alertsWebhook      = "alerts"
	alertsGitHubConn   = "github-alerts"
	alertsGitHubSecret = "jingles-github-alerts"
	digestConn         = "slack-digest"
	digestSecret       = "jingles-slack-digest"
)

var (
	builtDir  string
	builtOnce sync.Once
	built     []*adapterDir
	builtErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if builtDir != "" {
		os.RemoveAll(builtDir)
	}
	os.Exit(code)
}

// testAdapters are the repo's adapters, built once for every test.
func testAdapters(t *testing.T) []*adapterDir {
	t.Helper()
	builtOnce.Do(func() {
		if built, builtErr = findAdapters(repoRoot); builtErr != nil {
			return
		}
		if builtDir, builtErr = os.MkdirTemp("", "configure-test-"); builtErr != nil {
			return
		}
		builtErr = buildAdapters(context.Background(), repoRoot, builtDir, built)
	})
	if builtErr != nil {
		t.Fatal(builtErr)
	}
	return built
}

// checkConfig checks cfg with the repo's adapters, each run as its pod runs
// it, as configure does.
func checkConfig(t *testing.T, cfg *check.Config) (*check.Config, error) {
	t.Helper()
	procs := &servers{ads: testAdapters(t), dir: t.TempDir()}
	defer procs.Close()
	cfg, _, err := check.Connections(context.Background(), cfg, procs.Client)
	return cfg, err
}

// An adapter is a module in adapters/ whose root package is main; nothing
// else there is one.
func TestFindAdapters(t *testing.T) {
	repo := t.TempDir()
	for f, text := range map[string]string{
		"adapters/a/go.mod":            "module a\n",
		"adapters/a/main.go":           "package main\n\nfunc main() {}\n",
		"adapters/a/deploy.yaml":       "keys:\n  A_KEY: { required: true }\nsecrets:\n  a-secret: [A_KEY]\n",
		"adapters/lib/go.mod":          "module lib\n",
		"adapters/lib/lib.go":          "package lib\n",
		"adapters/nomod/main.go":       "package main\n\nfunc main() {}\n",
		"adapters/empty/go.mod":        "module empty\n",
		"adapters/a/enginetest/go.mod": "module a/enginetest\n",
	} {
		p := filepath.Join(repo, f)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ads, err := findAdapters(repo)
	if err != nil {
		t.Fatal(err)
	}
	if len(ads) != 1 || ads[0].name != "a" || !ads[0].deploy.Keys["A_KEY"].Required || len(ads[0].deploy.Secrets["a-secret"]) != 1 {
		t.Errorf("adapters = %+v", ads)
	}
	// The repo's own each report their directory's name (buildAdapters checks it).
	if len(testAdapters(t)) == 0 {
		t.Error("no adapters in the repo")
	}
}

// A deploy.yaml names only the keys it declares.
func TestDeployRefuses(t *testing.T) {
	for name, text := range map[string]string{
		"undeclared":   "config:\n  owner: ${NOPE}\n",
		"secret key":   "secrets:\n  s: [NOPE]\n",
		"needs":        "connections:\n  c: { needs: [NOPE] }\n",
		"unknown":      "keyz: {}\n",
		"bad default":  "keys:\n  K: { default: x, one_of: [y] }\n",
		"bad match":    "keys:\n  K: { match: '(' }\n",
		"alerts needs": "alerts:\n  needs: [NOPE]\n",
		"no list":      "instances:\n  list: NOPE\n  prefix: P_\n",
		"not a list":   "keys:\n  L: {}\ninstances:\n  list: L\n  prefix: P_\n",
		"bad prefix":   "keys:\n  L: { list: true }\ninstances:\n  list: L\n  prefix: p\n",
		"name key":     "keys:\n  L: { list: true }\ninstances:\n  list: L\n  prefix: P_\n  keys:\n    NAME: {}\n",
		"inst config":  "keys:\n  L: { list: true }\ninstances:\n  list: L\n  prefix: P_\n  config:\n    c.${NAME}: ${NOPE}\n",
		"inst path":    "keys:\n  L: { list: true }\ninstances:\n  list: L\n  prefix: P_\n  config:\n    c.${NOPE}: x\n",
		"inst secret":  "keys:\n  L: { list: true }\ninstances:\n  list: L\n  prefix: P_\n  secrets:\n    s-${NAME}: [NOPE]\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := filepath.Join(t.TempDir(), deployFile)
			if err := os.WriteFile(f, []byte(text), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := readDeploy(f); err == nil {
				t.Error("no error")
			}
		})
	}
}

func TestExpand(t *testing.T) {
	keys := map[string]keyDecl{"L": {List: true}, "S": {}}
	env := map[string]string{"L": "a, b,,c", "S": "o/r#7"}
	for in, want := range map[string]string{
		"${L}":        "[a b c]",
		"x ${S}":      "x o/r#7",
		"${S%#*}":     "o/r",
		"${S%nope*}":  "o/r#7",
		"$S and ${L}": "o/r#7 and a, b,,c",
	} {
		if got := fmt.Sprint(expand(in, keys, env)); got != want {
			t.Errorf("expand(%q) = %q, want %q", in, got, want)
		}
	}
	got := expand(map[string]any{"scope": []any{"${S%#*}"}, "list": "${L}"}, keys, env)
	if fmt.Sprint(got) != "map[list:[a b c] scope:[o/r]]" {
		t.Errorf("nested: %v", got)
	}
}
