package sandbox

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/k8s"
)

const repo = "inference-sim/inference-sim"

// TestMain lets the test binary stand in for jingles-npm-lock, so the deps
// script test runs the real lockfile check.
func TestMain(m *testing.M) {
	if os.Getenv("JINGLES_TEST_NPM_LOCK") == "1" {
		os.Exit(NpmLockMain(os.Args[1:], os.Stdout))
	}
	os.Exit(m.Run())
}

func testConfig(t *testing.T, dataDir, image string) *config.Config {
	t.Helper()
	cfg, err := config.Parse(fmt.Appendf(nil, `
owner: jgchn
connections:
  github:
    adapter: github
    repos: [%s]
llm: { base_url: http://llm.example }
images: { agent: ghcr.io/jgchn/jingles:main, sandbox: %q }
cluster: { data_dir: %s }
`, repo, image, dataDir))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// setup is a config over a temp data dir and a running run whose worktree has
// .git and pkg/.
func setup(t *testing.T) (*config.Config, *core.Run) {
	t.Helper()
	dataDir := t.TempDir()
	run := &core.Run{ID: 5, Agent: "pr-reviewer", Subject: ghclient.Key("github", core.KindPR, repo, 7),
		Status: core.RunRunning, AgentsConfigMap: "agents-1"}
	wt := k8s.WorktreeDir(dataDir, run.Subject)
	for _, d := range []string{".git", "pkg"} {
		if err := os.MkdirAll(filepath.Join(wt, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return testConfig(t, dataDir, "ghcr.io/jgchn/jingles-sandbox:main"), run
}

func envMap(c corev1.Container) map[string]string {
	m := map[string]string{}
	for _, e := range c.Env {
		m[e.Name] = e.Value
	}
	return m
}

func lockedDown(t *testing.T, pod *corev1.PodSpec) {
	t.Helper()
	if *pod.AutomountServiceAccountToken || *pod.EnableServiceLinks || !*pod.SecurityContext.RunAsNonRoot {
		t.Errorf("pod = %+v", pod)
	}
	for _, c := range append(pod.InitContainers, pod.Containers...) {
		if !*c.SecurityContext.ReadOnlyRootFilesystem || *c.SecurityContext.AllowPrivilegeEscalation {
			t.Errorf("%s security = %+v", c.Name, c.SecurityContext)
		}
		if len(c.EnvFrom) > 0 || slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.ValueFrom != nil }) {
			t.Errorf("%s takes env from elsewhere", c.Name)
		}
		if c.Resources.Limits.Cpu().IsZero() || c.Resources.Limits.Memory().IsZero() {
			t.Errorf("%s has no limits", c.Name)
		}
	}
	for _, v := range pod.Volumes {
		if v.Secret != nil || v.Projected != nil || v.ConfigMap != nil {
			t.Errorf("volume %s brings in config or secrets", v.Name)
		}
	}
	b, _ := json.Marshal(pod)
	for _, bad := range []string{"TOKEN", "LITELLM", "jingles-github"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("pod mentions %s", bad)
		}
	}
}

func pvc(c corev1.Container) map[string]bool {
	m := map[string]bool{}
	for _, vm := range c.VolumeMounts {
		if vm.Name == "data" {
			m[vm.SubPath] = vm.ReadOnly
		}
	}
	return m
}

func TestSandboxJobSpecIsLockedDown(t *testing.T) {
	cfg, run := setup(t)
	long := 99999
	job, err := BuildSandboxJob(cfg, run, Request{Argv: []string{"go", "test", "./..."}, Cwd: "pkg", TimeoutS: &long}, "sb")
	if err != nil {
		t.Fatal(err)
	}
	pod := &job.Spec.Template.Spec
	c := pod.Containers[0]
	wt := k8s.WorktreeDir(cfg.Cluster.DataDir, run.Subject)
	// deploy/base/networkpolicies.yaml denies all traffic to this role.
	if job.Labels[k8s.LabelRole] != "sandbox" || pod.ServiceAccountName != "jingles-agent" {
		t.Errorf("labels = %v", job.Labels)
	}
	if *job.Spec.ActiveDeadlineSeconds != 900 || *job.Spec.BackoffLimit != 0 {
		t.Errorf("deadline = %d, capped at limits.test_timeout", *job.Spec.ActiveDeadlineSeconds)
	}
	lockedDown(t, pod)
	if !slices.Equal(c.Command, []string{"go", "test", "./..."}) || c.WorkingDir != wt+"/pkg" || c.Image != cfg.Images["sandbox"] {
		t.Errorf("container = %+v", c)
	}
	var writable []string
	for _, m := range c.VolumeMounts {
		if !m.ReadOnly {
			writable = append(writable, m.MountPath)
		}
	}
	slices.Sort(writable)
	if !slices.Equal(writable, []string{"/tmp", wt}) {
		t.Errorf("writable = %v", writable)
	}
	// Nothing from the PVC is writable: the worktree is an emptyDir copy.
	if fmt.Sprint(pvc(c)) != "map[cache/runs/5:true]" {
		t.Errorf("PVC mounts = %v", pvc(c))
	}
	if env := envMap(c); env["GOMODCACHE"] != filepath.Join(cfg.Cluster.DataDir, "cache/runs/5/go") || env["GOPROXY"] != "off" {
		t.Errorf("env = %v", env)
	}
	vols := map[string]corev1.Volume{}
	for _, v := range pod.Volumes {
		vols[v.Name] = v
	}
	if vols["worktree"].EmptyDir.SizeLimit.String() != "10Gi" || vols["scratch"].EmptyDir.SizeLimit.String() != "4Gi" {
		t.Errorf("volumes = %+v", vols)
	}
	one := 1
	if job, _ := BuildSandboxJob(cfg, run, Request{Argv: []string{"ls"}, Cwd: ".", TimeoutS: &one}, "sb"); *job.Spec.ActiveDeadlineSeconds != 1 {
		t.Errorf("deadline = %d", *job.Spec.ActiveDeadlineSeconds)
	}
}

func TestSandboxCopiesWorktreeAndNodeModulesReadOnly(t *testing.T) {
	cfg, run := setup(t)
	job, err := BuildSandboxJob(cfg, run, Request{Argv: []string{"ls"}, Cwd: "."}, "sb")
	if err != nil {
		t.Fatal(err)
	}
	cp := job.Spec.Template.Spec.InitContainers[0]
	wt := k8s.WorktreeDir(cfg.Cluster.DataDir, run.Subject)
	cache := k8s.RunCacheDir(cfg.Cluster.DataDir, run.ID)
	mounts := map[string]corev1.VolumeMount{}
	for _, m := range cp.VolumeMounts {
		mounts[m.MountPath] = m
	}
	if src := mounts[worktreeSrc]; src.Name != "data" || src.SubPath != rel(t, cfg.Cluster.DataDir, wt) || !src.ReadOnly {
		t.Errorf("source = %+v", src)
	}
	if dst := mounts[wt]; dst.Name != "worktree" || dst.ReadOnly {
		t.Errorf("destination = %+v", dst)
	}
	if c := mounts[cache]; !c.ReadOnly || c.SubPath != "cache/runs/5" {
		t.Errorf("cache = %+v", c)
	}
	if !slices.Equal(cp.Command, []string{"sh", "-ec", CopyScript}) {
		t.Errorf("command = %v", cp.Command)
	}
	if env := envMap(cp); env["WORKTREE"] != wt || env["RUN_CACHE"] != cache {
		t.Errorf("env = %v", env)
	}
}

func TestDepsJobSpec(t *testing.T) {
	cfg, run := setup(t)
	job, err := BuildDepsJob(cfg, run, "deps")
	if err != nil {
		t.Fatal(err)
	}
	pod := &job.Spec.Template.Spec
	c, cp := pod.Containers[0], pod.InitContainers[0]
	wt := k8s.WorktreeDir(cfg.Cluster.DataDir, run.Subject)
	if job.Labels[k8s.LabelRole] != "deps" || c.Image != cfg.Images["sandbox"] || c.Command[0] != "sh" {
		t.Errorf("job = %+v", job)
	}
	for _, s := range []string{"npm ci --ignore-scripts", "go mod download", "-name .npmrc -exec rm -rf", NpmLockCommand + ` "$dir"`} {
		if !strings.Contains(c.Command[2], s) {
			t.Errorf("script lacks %q", s)
		}
	}
	lockedDown(t, pod)
	// Runs on an emptyDir copy; the run's cache is the only PVC mount, and the only
	// writable one.
	if c.WorkingDir != wt || fmt.Sprint(pvc(c)) != "map[cache/runs/5:false]" {
		t.Errorf("deps mounts = %v at %s", pvc(c), c.WorkingDir)
	}
	if fmt.Sprint(pvc(cp)) != fmt.Sprintf("map[%s:true]", rel(t, cfg.Cluster.DataDir, wt)) {
		t.Errorf("copy mounts = %v", pvc(cp))
	}
	if _, ok := envMap(cp)["RUN_CACHE"]; ok {
		t.Error("deps copy brings node_modules in")
	}
	env := envMap(c)
	cache := k8s.RunCacheDir(cfg.Cluster.DataDir, run.ID)
	for k, v := range map[string]string{
		"GOMODCACHE": cache + "/go", "NPM_CONFIG_CACHE": cache + "/npm", "GOPROXY": "https://proxy.golang.org",
		"GOTOOLCHAIN": "local", "GOSUMDB": "sum.golang.org", "GOWORK": "off", "GOFLAGS": "", "GONOSUMDB": "",
		"GOPRIVATE": "", "NPM_CONFIG_USERCONFIG": "/tmp/npmrc-user", "NPM_CONFIG_GLOBALCONFIG": "/tmp/npmrc-global",
		"NPM_CONFIG_REGISTRY": "https://registry.npmjs.org/",
	} {
		if got, ok := env[k]; !ok || got != v {
			t.Errorf("env %s = %q, want %q", k, got, v)
		}
	}
	if *job.Spec.ActiveDeadlineSeconds != 900 {
		t.Errorf("deadline = %d", *job.Spec.ActiveDeadlineSeconds)
	}
}

func TestPullPolicyTrustsOnlyImmutableImages(t *testing.T) {
	for image, want := range map[string]corev1.PullPolicy{
		"ghcr.io/jgchn/jingles:main":                       corev1.PullAlways,
		"ghcr.io/jgchn/jingles:" + strings.Repeat("a", 40): corev1.PullIfNotPresent,
	} {
		cfg, run := setup(t)
		cfg = testConfig(t, cfg.Cluster.DataDir, image)
		d, _ := BuildDepsJob(cfg, run, "d")
		s, _ := BuildSandboxJob(cfg, run, Request{Argv: []string{"ls"}, Cwd: "."}, "s")
		for _, j := range []*corev1.PodSpec{&d.Spec.Template.Spec, &s.Spec.Template.Spec} {
			for _, c := range append(j.InitContainers, j.Containers...) {
				if c.ImagePullPolicy != want {
					t.Errorf("%s: %s pulls %s", image, c.Name, c.ImagePullPolicy)
				}
			}
		}
	}
}

func TestResolveCwd(t *testing.T) {
	cfg, run := setup(t)
	wt := k8s.WorktreeDir(cfg.Cluster.DataDir, run.Subject)
	if err := os.Symlink(t.TempDir(), filepath.Join(wt, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(wt, "pkg"), filepath.Join(wt, "inner")); err != nil {
		t.Fatal(err)
	}
	for _, cwd := range []string{"..", "pkg/../..", "/etc", "missing", "out", "pkg/.."} {
		if got, err := ResolveCwd(wt, cwd); err == nil {
			t.Errorf("ResolveCwd(%q) = %s", cwd, got)
		}
	}
	for cwd, want := range map[string]string{".": wt, "inner": wt + "/pkg", "pkg": wt + "/pkg", "./pkg/": wt + "/pkg"} {
		if got, err := ResolveCwd(wt, cwd); err != nil || got != want {
			t.Errorf("ResolveCwd(%q) = %s, %v; want %s", cwd, got, err, want)
		}
	}
}

func sh(t *testing.T, script, dir string, env ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("sh", "-ec", script)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

// A deps Job past cluster.run_cache_size empties the run's cache (read-only Go
// module dirs included) and stops downloading, with a note for the agent.
func TestDepsScriptCapsTheRunCache(t *testing.T) {
	root := t.TempDir()
	bin, work, cache, tmp := filepath.Join(root, "bin"), filepath.Join(root, "work"), filepath.Join(root, "cache"), filepath.Join(root, "tmp")
	calls := filepath.Join(root, "calls")
	write(t, filepath.Join(bin, "go"), fmt.Sprintf(`#!/bin/sh
echo "go $* in $PWD" >>%s
mkdir -p "$RUN_CACHE/go/m@v1" && head -c 65536 /dev/zero >"$RUN_CACHE/go/m@v1/blob" && chmod -R a-w "$RUN_CACHE/go/m@v1"
`, calls))
	os.Chmod(filepath.Join(bin, "go"), 0o755)
	write(t, filepath.Join(work, "a", "go.mod"), "module a\n")
	write(t, filepath.Join(work, "b", "go.mod"), "module b\n")
	os.MkdirAll(cache, 0o755)
	os.MkdirAll(tmp, 0o755)

	out, err := sh(t, DepsScript, work, "PATH="+bin+":"+os.Getenv("PATH"), "TMPDIR="+tmp, "RUN_CACHE="+cache, "RUN_CACHE_LIMIT_KB=32")
	if err == nil {
		t.Errorf("a capped download succeeded: %s", out)
	}
	if left, _ := os.ReadDir(cache); len(left) != 0 {
		t.Errorf("cache left with %d entries", len(left))
	}
	if b, _ := os.ReadFile(calls); strings.Count(string(b), "go mod download") != 1 {
		t.Errorf("downloads went on past the cap: %s", b)
	}
	if !strings.Contains(out, NotePrefix+"dependencies passed the run's cache limit") {
		t.Errorf("no note: %s", out)
	}
}

const registryTGZ = "https://registry.npmjs.org/x/-/x-1.0.0.tgz"

var goodLock = `{"packages": {"node_modules/x": {"resolved": "` + registryTGZ + `"}}}`

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// DepsScript for real, with stub go and npm on PATH and this test binary as
// jingles-npm-lock: .npmrc files go, a bad lockfile skips npm with a note, a good
// one runs npm ci and lands node_modules in the cache.
func TestDepsScriptRefusesLockfilesWithNonRegistrySources(t *testing.T) {
	root := t.TempDir()
	bin, work, cache, tmp := filepath.Join(root, "bin"), filepath.Join(root, "work"), filepath.Join(root, "cache"), filepath.Join(root, "tmp")
	calls := filepath.Join(root, "calls")
	for _, tool := range []string{"go", "npm"} {
		write(t, filepath.Join(bin, tool), fmt.Sprintf("#!/bin/sh\necho \"%s $* in $PWD\" >>%s\nmkdir -p node_modules/x\n", tool, calls))
	}
	self, _ := os.Executable()
	write(t, filepath.Join(bin, NpmLockCommand), fmt.Sprintf("#!/bin/sh\nJINGLES_TEST_NPM_LOCK=1 exec %q \"$@\"\n", self))
	for _, f := range []string{"go", "npm", NpmLockCommand} {
		os.Chmod(filepath.Join(bin, f), 0o755)
	}
	for _, d := range []string{"ok", "bad", "nolock"} {
		write(t, filepath.Join(work, d, "package.json"), "{}")
	}
	write(t, filepath.Join(work, "ok", "package-lock.json"), goodLock)
	write(t, filepath.Join(work, "bad", "package-lock.json"), `{"packages": {"node_modules/y": {"resolved": "git+ssh://git@github.com/a/y.git"}}}`)
	write(t, filepath.Join(work, "ok", ".npmrc"), "registry=https://evil.example/\n")
	write(t, filepath.Join(work, ".npmrc"), "x=1\n")
	write(t, filepath.Join(work, "mod", "go.mod"), "module m\n")
	os.MkdirAll(cache, 0o755)
	os.MkdirAll(tmp, 0o755)

	out, err := sh(t, DepsScript, work, "PATH="+bin+":"+os.Getenv("PATH"), "TMPDIR="+tmp, "RUN_CACHE="+cache, "RUN_CACHE_LIMIT_KB=1048576")
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if npmrcs, _ := filepath.Glob(filepath.Join(work, "*", ".npmrc")); len(npmrcs) > 0 {
		t.Errorf(".npmrc left: %v", npmrcs)
	}
	if _, err := os.Stat(filepath.Join(work, ".npmrc")); err == nil {
		t.Error("top .npmrc left")
	}
	b, _ := os.ReadFile(calls)
	log := string(b)
	if !strings.Contains(log, "npm ci --ignore-scripts") || !strings.Contains(log, "/ok") ||
		strings.Contains(log, "/bad") || strings.Contains(log, "/nolock") || !strings.Contains(log, "go mod download in ") || !strings.Contains(log, "/work/mod") {
		t.Errorf("calls = %s", log)
	}
	if fi, err := os.Stat(filepath.Join(cache, "node_modules", "ok", "node_modules", "x")); err != nil || !fi.IsDir() {
		t.Error("node_modules not in the cache")
	}
	var notes []string
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, NotePrefix) {
			notes = append(notes, line)
		}
	}
	slices.Sort(notes)
	if len(notes) != 2 || !strings.Contains(notes[0], "skipped npm ci in ./bad (package-lock.json: ") ||
		!strings.Contains(notes[0], "git+ssh") || !strings.Contains(notes[1], "skipped npm ci in ./nolock (no lockfile)") {
		t.Errorf("notes = %q", notes)
	}
}

func TestCopyScriptMergesNodeModulesFromTheRunCache(t *testing.T) {
	root := t.TempDir()
	src, dst, cache := filepath.Join(root, "src"), filepath.Join(root, "dst"), filepath.Join(root, "cache")
	write(t, filepath.Join(src, "web", "package.json"), "")
	os.MkdirAll(filepath.Join(cache, "node_modules", "web", "node_modules", "x"), 0o755)
	os.MkdirAll(dst, 0o755)
	if out, err := sh(t, CopyScript, root, "WORKTREE_SRC="+src, "WORKTREE="+dst, "RUN_CACHE="+cache); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for _, p := range []string{"web/package.json", "web/node_modules/x"} {
		if _, err := os.Stat(filepath.Join(dst, p)); err != nil {
			t.Errorf("%s not copied", p)
		}
	}
}

// A partial copy must stop the init container, not run tests on half a tree.
func TestCopyScriptFailsWhenAnEntryCannotBeCopied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable files")
	}
	root := t.TempDir()
	src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
	os.MkdirAll(filepath.Join(src, "a"), 0o755)
	write(t, filepath.Join(src, "b"), "x")
	os.Chmod(filepath.Join(src, "b"), 0)
	defer os.Chmod(filepath.Join(src, "b"), 0o600)
	os.MkdirAll(dst, 0o755)
	if _, err := sh(t, CopyScript, root, "WORKTREE_SRC="+src, "WORKTREE="+dst); err == nil {
		t.Error("a failed copy succeeded")
	}
}

// The emptyDir root is not the pod UID's, so copying src/. onto it fails on the
// cluster; here the sign is that the root keeps its own mtime.
func TestCopyScriptLeavesTheDestinationRootAlone(t *testing.T) {
	root := t.TempDir()
	src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
	os.MkdirAll(filepath.Join(src, "a"), 0o755)
	write(t, filepath.Join(src, ".hidden"), "x")
	os.MkdirAll(dst, 0o755)
	epoch := time.Unix(0, 0)
	os.Chtimes(src, epoch, epoch)
	if out, err := sh(t, CopyScript, root, "WORKTREE_SRC="+src, "WORKTREE="+dst); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(dst, ".hidden")); string(b) != "x" {
		t.Error("dotfile not copied")
	}
	if fi, _ := os.Stat(dst); fi.ModTime().Equal(epoch) {
		t.Error("the destination root took the source's mtime")
	}
}

// rel is path under dataDir, as a PVC subPath.
func rel(t *testing.T, dataDir, path string) string {
	t.Helper()
	r, err := filepath.Rel(dataDir, path)
	if err != nil {
		t.Fatal(err)
	}
	return r
}
