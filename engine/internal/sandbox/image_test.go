package sandbox

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	corev1 "k8s.io/api/core/v1"

	"github.com/jgchn/jingles/engine/internal/adapter/adaptertest"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/k8s"
)

// The image checks (tests/test_image.py's, for the Go engine): they run only inside
// the built image, under scripts/engine-image-check.sh, as an arbitrary UID with a
// read-only root and $JINGLES_UNOWNED_DIR, a root-owned writable mount that stands in
// for an emptyDir root the pod's UID can write into but does not own. Each runs a Job
// container's own command and env with real sh, cp, npm, and go against the network,
// so what the stubs in jobs_test.go hide shows up: mount roots, npm config, the
// registries.

// unowned is the emptyDir stand-in, emptied after the test; it skips the test
// outside the image.
func unowned(t *testing.T) string {
	t.Helper()
	if os.Getenv("JINGLES_IMAGE_TEST") != "1" {
		t.Skip("runs in the image (scripts/engine-image-check.sh)")
	}
	root := os.Getenv("JINGLES_UNOWNED_DIR")
	fi, err := os.Stat(root)
	if err != nil {
		t.Fatalf("$JINGLES_UNOWNED_DIR: %v", err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) == os.Getuid() {
		t.Fatalf("%s must not be owned by this UID", root)
	}
	if entries, _ := os.ReadDir(root); len(entries) > 0 {
		t.Fatalf("%s must start empty", root) // it is emptied after each test
	}
	t.Cleanup(func() {
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			os.RemoveAll(filepath.Join(root, e.Name()))
		}
	})
	return root
}

// fixture is a copy of testdata/deps-project this UID owns: a Go module and an
// npm project with a registry-only lockfile.
func fixture(t *testing.T) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "src")
	if out, err := exec.Command("cp", "-R", "testdata/deps-project", dst).CombinedOutput(); err != nil {
		t.Fatalf("copying the fixture: %v\n%s", err, out)
	}
	return dst
}

// runContainer runs a Job container's command with its env, overridden by
// remap, in dir.
func runContainer(t *testing.T, c corev1.Container, remap map[string]string, dir string) (string, error) {
	t.Helper()
	env := []string{"PATH=" + os.Getenv("PATH")}
	for _, e := range c.Env {
		v := e.Value
		if r, ok := remap[e.Name]; ok {
			v = r
		}
		env = append(env, e.Name+"="+v)
	}
	cmd := exec.Command(c.Command[0], c.Command[1:]...)
	cmd.Dir, cmd.Env = dir, env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func imageJobs(t *testing.T) (copyC, deps corev1.Container, dataDir string) {
	t.Helper()
	dataDir = t.TempDir()
	// go mod download leaves the module cache read-only, which TempDir cannot remove.
	t.Cleanup(func() { exec.Command("chmod", "-R", "u+w", dataDir).Run() })
	cfg := testConfig(t, dataDir, "sandbox:check")
	run := &core.Run{ID: 7, Agent: "pr-fixer", Subject: adaptertest.Key(adaptertest.KindItem, repo+"#7")}
	if err := os.MkdirAll(k8s.WorktreeDir(dataDir, run.Subject), 0o755); err != nil {
		t.Fatal(err)
	}
	job, err := BuildDepsJob(cfg, run, "check")
	if err != nil {
		t.Fatal(err)
	}
	spec := job.Spec.Template.Spec
	return spec.InitContainers[0], spec.Containers[0], dataDir
}

func TestImageCopiesIntoAnUnownedMountRoot(t *testing.T) {
	dst := unowned(t)
	copyC, _, _ := imageJobs(t)
	src := fixture(t)
	write(t, filepath.Join(src, ".hidden"), "x")
	if out, err := runContainer(t, copyC, map[string]string{"WORKTREE_SRC": src, "WORKTREE": dst}, dst); err != nil {
		t.Fatalf("copy: %v\n%s", err, out)
	}
	for _, f := range []string{"web/package.json", ".hidden"} {
		if _, err := os.Stat(filepath.Join(dst, f)); err != nil {
			t.Errorf("%s was not copied: %v", f, err)
		}
	}
}

func TestImageCopyFailsOnAnUnreadableEntry(t *testing.T) {
	dst := unowned(t)
	copyC, _, _ := imageJobs(t)
	src := filepath.Join(t.TempDir(), "src")
	write(t, filepath.Join(src, "a", "x"), "x")
	write(t, filepath.Join(src, "b"), "x")
	if err := os.Chmod(filepath.Join(src, "b"), 0); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(filepath.Join(src, "b"), 0o600)
	if _, err := runContainer(t, copyC, map[string]string{"WORKTREE_SRC": src, "WORKTREE": dst}, dst); err == nil {
		t.Error("the copy succeeded with an entry it could not read")
	}
}

// The deps Job's copy and DepsScript, as the cluster runs them, with real npm and go.
func TestImageDepsPrefetchWithRealNpmAndGo(t *testing.T) {
	dst := unowned(t)
	copyC, deps, dataDir := imageJobs(t)
	if out, err := runContainer(t, copyC, map[string]string{"WORKTREE_SRC": fixture(t), "WORKTREE": dst}, dst); err != nil {
		t.Fatalf("copy: %v\n%s", err, out)
	}
	// The Job's scratch mount moves to a temp dir; the run cache, under the data dir
	// (itself in the temp dir here), stays where the test looks for it.
	scratchDir := t.TempDir()
	remap := map[string]string{}
	var cache, modCache string
	for _, e := range deps.Env {
		switch {
		case e.Name == "RUN_CACHE":
			cache = e.Value
		case e.Name == "GOMODCACHE":
			modCache = e.Value
		}
		if (e.Value == scratch || strings.HasPrefix(e.Value, scratch+"/")) && !strings.HasPrefix(e.Value, dataDir) {
			remap[e.Name] = scratchDir + strings.TrimPrefix(e.Value, scratch)
		}
	}
	out, err := runContainer(t, deps, remap, dst)
	if err != nil {
		t.Fatalf("deps: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(cache, "node_modules", "web", "node_modules", "is-number", "package.json")); err != nil {
		t.Errorf("npm ci left no is-number in the run cache: %v\n%s", err, out)
	}
	if m, _ := filepath.Glob(filepath.Join(modCache, "github.com", "google", "go-cmp@v0.6.0")); len(m) == 0 {
		t.Errorf("go mod download left no go-cmp in %s\n%s", modCache, out)
	}
}
