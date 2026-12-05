package runner

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/jgchn/jingles/engine/internal/config"
)

const testRepo = "inference-sim/inference-sim"

// result is what a helper's main returned and printed.
type result struct {
	code           int
	stdout, stderr string
}

func runMain(main func(ctx context.Context, args []string, stdout, stderr io.Writer) int, args ...string) result {
	var out, errb bytes.Buffer
	code := main(context.Background(), args, &out, &errb)
	return result{code, out.String(), errb.String()}
}

// gitT runs git with no global or system config and a fixed identity.
func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func writeFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// testMirror is a data dir with a mirror of a local repo whose refs/pull/7/head
// is its main branch's tip.
type testMirror struct {
	data, src, mirror, head string
}

func newTestMirror(t *testing.T) testMirror {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir()) // macOS temp dirs sit behind a symlink
	if err != nil {
		t.Fatal(err)
	}
	m := testMirror{data: filepath.Join(root, "data"), src: filepath.Join(root, "src")}
	gitT(t, root, "init", "-q", "-b", "main", m.src)
	writeFile(t, filepath.Join(m.src, "a.go"), "package a\n")
	gitT(t, m.src, "add", ".")
	gitT(t, m.src, "commit", "-qm", "init")
	gitT(t, m.src, "update-ref", "refs/pull/7/head", "HEAD")
	m.mirror = MirrorDir(m.data, testRepo)
	if err := os.MkdirAll(filepath.Dir(m.mirror), 0o755); err != nil {
		t.Fatal(err)
	}
	gitT(t, root, "clone", "-q", "--mirror", m.src, m.mirror)
	m.head = gitT(t, m.src, "rev-parse", "HEAD")
	return m
}

// worktree prepares PR 7's worktree from the mirror.
func (m testMirror) worktree(t *testing.T, identity bool) (string, string) {
	t.Helper()
	w := Worktree{Mirror: m.mirror, Dir: WorktreeDir(m.data, testRepo, 7), Ref: "refs/pull/7/head"}
	name, email := "", ""
	if identity {
		name, email = "jgchn", "jgchn@users.noreply.github.com"
	}
	sha, err := w.Prepare(name, email)
	if err != nil {
		t.Fatal(err)
	}
	return w.Dir, sha
}

func testConfig(t *testing.T, dataDir string) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(`
owner: jgchn
connections:
  github:
    adapter: github
    repos: [` + testRepo + `]
llm: { base_url: "https://litellm.test" }
models: { default: opus-internal }
images: { agent: img, sandbox: img }
cluster: { data_dir: "` + dataDir + `" }
`))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// MirrorDir is where the GitHub adapter keeps a repo's mirror.
func MirrorDir(dataDir, repo string) string {
	return filepath.Join(dataDir, "mirrors", repo+".git")
}

// WorktreeDir is a test worktree for PR or issue number.
func WorktreeDir(dataDir, repo string, number int) string {
	return filepath.Join(dataDir, "worktrees", repo, strconv.Itoa(number))
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
