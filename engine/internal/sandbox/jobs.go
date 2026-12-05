package sandbox

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/k8s"
)

const (
	scratch      = "/tmp"
	scratchLimit = "4Gi"
	// worktreeSrc is the PVC worktree, read-only, in the copy step.
	worktreeSrc = "/worktree-src"
	// GoProxy has no ",direct": modules never come from VCS hosts.
	GoProxy     = "https://proxy.golang.org"
	NpmRegistry = "https://registry.npmjs.org/"
	// NotePrefix marks deps output lines passed on to the agent.
	NotePrefix = "jingles-note: "
	// NpmLockCommand checks a project's lockfiles in the deps pod (NpmLockMain); the
	// sandbox image must provide it.
	NpmLockCommand = "jingles-npm-lock"
)

// DepsScript runs in the deps Job on its emptyDir copy of the worktree, so nothing
// it does reaches the PVC except the run's cache. Nothing from the PR executes: `go
// mod download` runs no package code and npm skips lifecycle scripts. Project
// .npmrc files are deleted (npm reads only the empty $TMPDIR/npmrc-user and
// npmrc-global), and a project (a dir with package.json) is skipped unless it has a
// lockfile and every lockfile npm reads there is registry-only. node_modules goes
// to the run cache, where the run's sandboxes pick it up. A cache past
// $RUN_CACHE_LIMIT_KB (cluster.run_cache_size) is emptied and the downloads stop:
// eight runs of torch-sized dependencies would fill the PVC.
var DepsScript = strings.ReplaceAll(strings.ReplaceAll(`
: >"$TMPDIR/npmrc-user"
: >"$TMPDIR/npmrc-global"
: >"$TMPDIR/notes"
find . -name .npmrc -exec rm -rf {} +
find . \( -name .git -o -name node_modules -o -name vendor \) -prune -o \
  -type f \( -name go.mod -o -name package.json \) -print >"$TMPDIR/manifests"
status=0
while IFS= read -r f; do
  dir=$(dirname "$f")
  case "$f" in
    */go.mod) (cd "$dir" && go mod download </dev/null) || status=1 ;;
    *)
      if ! why=$(NPM_LOCK "$dir"); then
        echo "skipped npm ci in $dir ($why)" >>"$TMPDIR/notes"
        continue
      fi
      (cd "$dir" && npm ci --ignore-scripts --no-audit --no-fund </dev/null) || status=1
      if [ -d "$dir/node_modules" ]; then
        mkdir -p "$RUN_CACHE/node_modules/$dir" &&
          cp -a "$dir/node_modules" "$RUN_CACHE/node_modules/$dir/" || status=1
      fi ;;
  esac
  if [ "$(du -sk "$RUN_CACHE" | cut -f1)" -gt "$RUN_CACHE_LIMIT_KB" ]; then
    chmod -R u+w "$RUN_CACHE" && find "$RUN_CACHE" -mindepth 1 -delete
    echo "dependencies passed the run's cache limit (cluster.run_cache_size), so none were kept" >>"$TMPDIR/notes"
    status=1
    break
  fi
done <"$TMPDIR/manifests"
sed "s/^/NOTE_PREFIX/" "$TMPDIR/notes"
exit $status
`, "NOTE_PREFIX", NotePrefix), "NPM_LOCK", NpmLockCommand)

// CopyScript is the init container of sandbox and deps Jobs: the PR worktree
// (read-only on the PVC) into the pod's emptyDir, then (sandbox only) the run's
// node_modules from its cache. Each top-level entry is copied into $WORKTREE, never
// "src/." onto it: $WORKTREE is an emptyDir root the pod's arbitrary UID does not
// own, so `cp -a src/. dst/` fails setting its times and mode. `-exec ... +` makes
// find exit nonzero when a cp fails, so `sh -e` stops instead of testing a partial
// copy; `sh -c` keeps it portable to BSD cp, which has no -t.
const CopyScript = `
copy_into() { find "$1" -mindepth 1 -maxdepth 1 -exec sh -c 'cp -a "$@" "$0"' "$2" {} +; }
copy_into "$WORKTREE_SRC" "$WORKTREE/"
if [ -n "${RUN_CACHE:-}" ] && [ -d "$RUN_CACHE/node_modules" ]; then
  copy_into "$RUN_CACHE/node_modules" "$WORKTREE/"
fi
`

// ResolveCwd is the absolute working dir for cwd inside worktree. It refuses cwd
// that escapes it: "..", absolute paths, or symlinks pointing outside.
func ResolveCwd(worktree, cwd string) (string, error) {
	if path.IsAbs(cwd) || strings.HasPrefix(cwd, `\`) || slices.Contains(strings.Split(cwd, "/"), "..") {
		return "", fmt.Errorf("cwd must be relative to the worktree without '..': %q", cwd)
	}
	root, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		return "", fmt.Errorf("cwd is not a directory: %q", cwd)
	}
	target, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(cwd)))
	if err != nil {
		return "", fmt.Errorf("cwd is not a directory: %q", cwd)
	}
	rel, err := filepath.Rel(root, target)
	if err != nil || !(rel == "." || filepath.IsLocal(rel)) {
		return "", fmt.Errorf("cwd resolves outside the worktree: %q", cwd)
	}
	if fi, err := os.Stat(target); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("cwd is not a directory: %q", cwd)
	}
	return filepath.Join(worktree, rel), nil
}

// Request is one POST /v1/exec body.
type Request struct {
	Argv     []string `json:"argv"`
	Cwd      string   `json:"cwd"`
	TimeoutS *int     `json:"timeout_s"`
}

// Response is its answer.
type Response struct {
	ExitCode int    `json:"exit_code"`
	Output   string `json:"output"`
	TimedOut bool   `json:"timed_out"`
}

func deadline(cfg *config.Config, req Request) int64 {
	limit := int64(time.Duration(cfg.Limits.TestTimeout).Seconds())
	d := limit
	if req.TimeoutS != nil {
		d = min(int64(*req.TimeoutS), limit)
	}
	return max(d, 1)
}

func jobName(role k8s.Role, runID int64) string {
	b := make([]byte, 4)
	rand.Read(b)
	return fmt.Sprintf("jingles-%s-%d-%s", role, runID, hex.EncodeToString(b))
}

// BuildSandboxJob is a fixed spec around req: an init container copies the PR
// worktree and the run's node_modules into a size-limited emptyDir, so PR code
// never writes to the PVC; that copy and a scratch emptyDir are the only writable
// mounts. No Secrets, no service account token, no network (its NetworkPolicy),
// non-root, read-only root filesystem, resource and time limits.
func BuildSandboxJob(cfg *config.Config, run *core.Run, req Request, name string) (*batchv1.Job, error) {
	c := cfg.Cluster
	worktree := k8s.WorktreeDir(c.DataDir, run.Subject)
	cwd, err := ResolveCwd(worktree, req.Cwd)
	if err != nil {
		return nil, err
	}
	cache := k8s.RunCacheDir(c.DataDir, run.ID)
	env := map[string]string{
		"HOME":           scratch,
		"TMPDIR":         scratch,
		"XDG_CACHE_HOME": scratch + "/cache",
		"GOCACHE":        scratch + "/go-build",
		"GOMODCACHE":     k8s.GoModCache(c.DataDir, run.ID),
		"GOPROXY":        "off", // no network: fail fast instead of hanging on DNS
		"GOTOOLCHAIN":    "local",
	}
	cacheMount, err := k8s.PVCMount(c.DataDir, cache, "", true)
	if err != nil {
		return nil, err
	}
	main := corev1.Container{
		Name:       "sandbox",
		Command:    req.Argv,
		WorkingDir: cwd,
		Env:        envVars(env),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "worktree", MountPath: worktree},
			cacheMount,
			{Name: "scratch", MountPath: scratch},
		},
	}
	return buildJob(cfg, run, k8s.RoleSandbox, name, main, cache, deadline(cfg, req))
}

// BuildDepsJob is the run's dependency pre-fetch: DepsScript on an emptyDir copy
// of the worktree (never the PVC worktree), writing only the run's cache, its one
// read/write PVC mount. npm and Go config come only from this env: project .npmrc
// files are deleted and the user and global npmrc are empty files, GOWORK=off
// ignores a go.work, and checksums are always verified against sum.golang.org.
// Same lockdown as a sandbox; its NetworkPolicy allows only DNS and HTTPS to the
// registries.
func BuildDepsJob(cfg *config.Config, run *core.Run, name string) (*batchv1.Job, error) {
	c := cfg.Cluster
	worktree := k8s.WorktreeDir(c.DataDir, run.Subject)
	cache := k8s.RunCacheDir(c.DataDir, run.ID)
	cacheLimit, err := k8s.Quantity(c.RunCacheSize)
	if err != nil {
		return nil, fmt.Errorf("cluster.run_cache_size: %w", err)
	}
	npmrc := scratch + "/npmrc" // two files: npm refuses one loaded as both
	env := map[string]string{
		"HOME":                       scratch,
		"TMPDIR":                     scratch,
		"XDG_CACHE_HOME":             scratch + "/cache",
		"RUN_CACHE":                  cache,
		"RUN_CACHE_LIMIT_KB":         strconv.FormatInt(cacheLimit.Value()/1024, 10),
		"GOCACHE":                    scratch + "/go-build",
		"GOMODCACHE":                 k8s.GoModCache(c.DataDir, run.ID),
		"GOPROXY":                    GoProxy,
		"GOSUMDB":                    "sum.golang.org",
		"GOFLAGS":                    "",
		"GONOSUMDB":                  "",
		"GONOPROXY":                  "",
		"GOPRIVATE":                  "",
		"GOINSECURE":                 "",
		"GOWORK":                     "off",
		"GOENV":                      "off",
		"GOTOOLCHAIN":                "local",
		"NPM_CONFIG_USERCONFIG":      npmrc + "-user",
		"NPM_CONFIG_GLOBALCONFIG":    npmrc + "-global",
		"NPM_CONFIG_REGISTRY":        NpmRegistry,
		"NPM_CONFIG_IGNORE_SCRIPTS":  "true",
		"NPM_CONFIG_CACHE":           cache + "/npm",
		"NPM_CONFIG_UPDATE_NOTIFIER": "false",
	}
	cacheMount, err := k8s.PVCMount(c.DataDir, cache, "", false)
	if err != nil {
		return nil, err
	}
	main := corev1.Container{
		Name:       "deps",
		Command:    []string{"sh", "-c", DepsScript},
		WorkingDir: worktree,
		Env:        envVars(env),
		VolumeMounts: []corev1.VolumeMount{
			{Name: "worktree", MountPath: worktree},
			cacheMount,
			{Name: "scratch", MountPath: scratch},
		},
	}
	limit := int64(time.Duration(cfg.Limits.TestTimeout).Seconds())
	return buildJob(cfg, run, k8s.RoleDeps, name, main, "", limit)
}

// buildJob wraps main in the shared pod and Job: the copy init container (with
// the run's node_modules when cache is set), the sandbox image, and the lockdown.
func buildJob(cfg *config.Config, run *core.Run, role k8s.Role, name string, main corev1.Container, cache string, deadline int64) (*batchv1.Job, error) {
	c := cfg.Cluster
	image := cfg.Images["sandbox"]
	if image == "" {
		return nil, errors.New("images.sandbox is not set")
	}
	res, err := k8s.Resources(c.SandboxResources.Requests, c.SandboxResources.Limits)
	if err != nil {
		return nil, fmt.Errorf("cluster.sandbox_resources: %w", err)
	}
	wtSize, err := k8s.Quantity(c.SandboxWorktreeSize)
	if err != nil {
		return nil, fmt.Errorf("cluster.sandbox_worktree_size: %w", err)
	}
	scratchSize, err := k8s.Quantity(scratchLimit)
	if err != nil {
		return nil, err
	}
	worktree := k8s.WorktreeDir(c.DataDir, run.Subject)
	src, err := k8s.PVCMount(c.DataDir, worktree, worktreeSrc, true)
	if err != nil {
		return nil, err
	}
	copyEnv := map[string]string{"WORKTREE_SRC": worktreeSrc, "WORKTREE": worktree}
	copyMounts := []corev1.VolumeMount{src, {Name: "worktree", MountPath: worktree}}
	if cache != "" {
		m, err := k8s.PVCMount(c.DataDir, cache, "", true)
		if err != nil {
			return nil, err
		}
		copyEnv["RUN_CACHE"] = cache
		copyMounts = append(copyMounts, m)
	}
	copyC := corev1.Container{
		Name:         "copy-worktree",
		Command:      []string{"sh", "-ec", CopyScript},
		Env:          envVars(copyEnv),
		VolumeMounts: copyMounts,
	}
	containers := []*corev1.Container{&copyC, &main}
	for _, ct := range containers {
		ct.Image, ct.ImagePullPolicy = image, k8s.PullPolicy(image)
		ct.Resources = res
		ct.SecurityContext = k8s.ContainerSecurity(true)
	}
	labels := k8s.Labels(role, run.ID)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(0)),
			ActiveDeadlineSeconds:   ptr(deadline),
			TTLSecondsAfterFinished: ptr(int32(time.Duration(c.JobTTL).Seconds())),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					InitContainers:               []corev1.Container{copyC},
					Containers:                   []corev1.Container{main},
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           c.AgentServiceAccount,
					AutomountServiceAccountToken: ptr(false),
					EnableServiceLinks:           ptr(false),
					SecurityContext:              k8s.PodSecurity(),
					Volumes: []corev1.Volume{
						k8s.DataVolume(c.PVC),
						k8s.EmptyDir("scratch", "", scratchSize),
						k8s.EmptyDir("worktree", "", wtSize),
					},
				},
			},
		},
	}, nil
}

func envVars(env map[string]string) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, corev1.EnvVar{Name: k, Value: env[k]})
	}
	return out
}

func ptr[T any](v T) *T { return &v }
