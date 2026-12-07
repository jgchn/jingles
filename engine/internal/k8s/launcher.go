package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/config"
)

// Paths and names inside a run's pod.
const (
	ConfigDir = "/etc/jingles" // jingles-config, as a directory so it reloads in place
	// AgentsDir is where the run's pinned agents ConfigMap is mounted.
	AgentsDir = "/etc/jingles-agents"
	// TokenDir holds TokenFile, the per-run token from the run's Secret.
	TokenDir  = "/var/run/jingles"
	TokenFile = TokenDir + "/" + tokenKey
	AgentHome = "/home/jingles" // emptyDir; the runner installs the claude config here
	scratch   = "/tmp"
	tokenKey  = "token"
)

// The LLM sidecar: the only container with the LiteLLM key.
const (
	LiteLLMSecret = "jingles-litellm"
	llmProxyName  = "llm-proxy"
	llmProxyPort  = 4000
	// LLMURL is the sidecar as the pod's containers reach it.
	LLMURL = "http://127.0.0.1:4000"
)

// It listens on 127.0.0.1 only, which the kubelet cannot reach, so the probe runs
// in the pod: the proxy dials itself.
var llmProxyProbe = []string{"jingles-llm-proxy", "--check"}

var llmProxyResources = corev1.ResourceRequirements{
	Requests: corev1.ResourceList{"cpu": resource.MustParse("50m"), "memory": resource.MustParse("64Mi")},
	Limits:   corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("256Mi")},
}

// Launcher starts run pods as Jobs. It implements core.Launcher.
type Launcher struct {
	Client    kubernetes.Interface
	Namespace string
	// Config is read on every launch, so a reloaded config.yaml applies to the
	// next run.
	Config func() *config.Config
}

var _ core.Launcher = (*Launcher)(nil)

// Launch creates the run's token Secret and Job. A Job that already exists for the
// run (created before a controller crash) is adopted. The run dir and the
// writable mounts (a worktree) are created on the PVC first: a subPath mount of a
// missing directory would be created by the kubelet as root.
func (l *Launcher) Launch(ctx context.Context, spec core.LaunchSpec) error {
	cfg := l.Config()
	dataDir := cfg.Cluster.DataDir
	tools, err := PinTools(dataDir, spec.Tools)
	if err != nil {
		return fmt.Errorf("run %d: %w", spec.Run.ID, err)
	}
	spec.Tools = tools
	job, err := BuildRunJob(cfg, spec)
	if err != nil {
		return err
	}
	dirs := []string{RunDir(dataDir, spec.Run.ID)}
	for _, m := range spec.Mounts {
		if !m.ReadOnly {
			dirs = append(dirs, m.Source)
		}
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}

	jobs := l.Client.BatchV1().Jobs(l.Namespace)
	created, err := jobs.Create(ctx, job, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		created, err = jobs.Get(ctx, job.Name, metav1.GetOptions{})
	}
	if err != nil {
		return fmt.Errorf("run %d: creating Job %s: %w", spec.Run.ID, job.Name, err)
	}
	// The pod waits in ContainerCreating until its token Secret exists. Owned by the
	// Job, the Secret goes when the Job's TTL removes it.
	if err := l.putToken(ctx, spec, created); err != nil {
		l.deleteJob(context.WithoutCancel(ctx), created.Name)
		return fmt.Errorf("run %d: token Secret: %w", spec.Run.ID, err)
	}
	return nil
}

func (l *Launcher) putToken(ctx context.Context, spec core.LaunchSpec, owner *batchv1.Job) error {
	if spec.Token == "" {
		return errors.New("no run token")
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:   TokenSecretName(spec.Run.ID),
			Labels: Labels(RoleRunToken, spec.Run.ID),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "batch/v1", Kind: "Job", Name: owner.Name, UID: owner.UID,
			}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{tokenKey: []byte(spec.Token)},
	}
	secrets := l.Client.CoreV1().Secrets(l.Namespace)
	_, err := secrets.Create(ctx, secret, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
	}
	return err
}

// Phase is what the run's Job says: pending until its pod is ready, then running,
// then succeeded or failed (a timeout is a failure); missing when there is no Job.
func (l *Launcher) Phase(ctx context.Context, runID int64) (core.JobPhase, error) {
	jobs, err := l.runJobs(ctx, runID)
	if err != nil || len(jobs) == 0 {
		return core.JobMissing, err
	}
	return jobPhase(&jobs[0]), nil
}

func jobPhase(job *batchv1.Job) core.JobPhase {
	if phase, _ := JobDone(job); phase != core.JobRunning {
		return phase
	}
	if job.Status.Ready != nil && *job.Status.Ready > 0 {
		return core.JobRunning
	}
	return core.JobPending
}

// PinTools is tools with each empty Key set to the connection's current tools
// (the link its adapter pod moves once a build is done), so the run keeps the
// tools it started with. A connection whose tools are not built yet is
// core.ErrNotReady: mounting a missing directory would have the kubelet make
// an empty one.
func PinTools(dataDir string, tools []core.ToolMount) ([]core.ToolMount, error) {
	out := slices.Clone(tools)
	for i, t := range out {
		root := core.ToolsDir(core.AdapterCacheDir(dataDir, t.Conn))
		if t.Key == "" {
			key, err := os.Readlink(filepath.Join(root, core.ToolsCurrent))
			if err != nil {
				return nil, fmt.Errorf("connection %s's tools are %w: %v", t.Conn, core.ErrNotReady, err)
			}
			out[i].Key = key
		}
		if !toolKeyRE.MatchString(out[i].Key) {
			return nil, fmt.Errorf("connection %s: tools key %q is not one its adapter pod makes", t.Conn, out[i].Key)
		}
		if fi, err := os.Stat(filepath.Join(root, out[i].Key)); err != nil || !fi.IsDir() {
			return nil, fmt.Errorf("connection %s's tools %s are %w: %v", t.Conn, out[i].Key, core.ErrNotReady, err)
		}
	}
	return out, nil
}

// toolKeyRE is a key runtime/supervisor files tools under.
var toolKeyRE = regexp.MustCompile(`^[0-9a-f]{1,64}$`)

// Cancel deletes the run's Job, its pod, and its token Secret. Nothing left is
// not an error.
func (l *Launcher) Cancel(ctx context.Context, runID int64) error {
	jobs, err := l.runJobs(ctx, runID)
	if err != nil {
		return err
	}
	var errs []error
	for _, j := range jobs {
		errs = append(errs, l.deleteJob(ctx, j.Name))
	}
	errs = append(errs, l.deleteToken(ctx, runID))
	return errors.Join(errs...)
}

// Cleanup is for a run that ended: it deletes the token Secret at once, rather
// than with the Job's TTL, the run's dependency cache, and its subject's worktree
// (one active run per subject, so no other run is using it).
func (l *Launcher) Cleanup(ctx context.Context, run core.Run) error {
	dataDir := l.Config().Cluster.DataDir
	return errors.Join(l.deleteToken(ctx, run.ID), RemoveRunCache(dataDir, run.ID), RemoveWorktree(dataDir, run.Subject))
}

// AgentJobs lists every run Job by run id, for the engine to match against its
// runs at startup: a queued run with a Job was launched just before a crash, and a
// running run without one is gone.
func (l *Launcher) AgentJobs(ctx context.Context) (map[int64]core.JobPhase, error) {
	list, err := l.Client.BatchV1().Jobs(l.Namespace).List(ctx, metav1.ListOptions{LabelSelector: Selector(RoleAgent, 0)})
	if err != nil {
		return nil, err
	}
	out := map[int64]core.JobPhase{}
	for i := range list.Items {
		if id, err := strconv.ParseInt(list.Items[i].Labels[LabelRunID], 10, 64); err == nil {
			out[id] = jobPhase(&list.Items[i])
		}
	}
	return out, nil
}

// Reconcile runs at startup, after the engine has settled its runs: active maps
// each run still queued or running to its subject. It deletes every sandbox and
// deps Job (nobody waits on them after a restart), the token Secrets and caches of
// runs that ended while the controller was down, and every worktree with no run on
// its subject. Agent Jobs are left to AgentJobs and their TTL.
func (l *Launcher) Reconcile(ctx context.Context, active map[int64]core.SubjectKey) error {
	var errs []error
	for _, role := range []Role{RoleSandbox, RoleDeps} {
		list, err := l.Client.BatchV1().Jobs(l.Namespace).List(ctx, metav1.ListOptions{LabelSelector: Selector(role, 0)})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, j := range list.Items {
			errs = append(errs, l.deleteJob(ctx, j.Name))
		}
	}
	secrets, err := l.Client.CoreV1().Secrets(l.Namespace).List(ctx, metav1.ListOptions{LabelSelector: Selector(RoleRunToken, 0)})
	errs = append(errs, err)
	if err == nil {
		for _, s := range secrets.Items {
			if id, err := strconv.ParseInt(s.Labels[LabelRunID], 10, 64); err == nil && !isActive(active, id) {
				errs = append(errs, l.deleteToken(ctx, id))
			}
		}
	}
	root := filepath.Dir(RunCacheDir(l.Config().Cluster.DataDir, 0))
	entries, err := os.ReadDir(root)
	if err != nil && !os.IsNotExist(err) {
		errs = append(errs, err)
	}
	for _, e := range entries {
		if id, err := strconv.ParseInt(e.Name(), 10, 64); err == nil && !isActive(active, id) {
			errs = append(errs, RemoveRunCache(l.Config().Cluster.DataDir, id))
		}
	}
	return errors.Join(append(errs, l.removeStaleWorktrees(active))...)
}

func isActive(active map[int64]core.SubjectKey, id int64) bool {
	_, ok := active[id]
	return ok
}

// removeStaleWorktrees deletes worktrees/<origin>/<kind>/<id> for every subject no
// active run is on: those of runs that ended while the controller was down, and
// any a crash left behind. The layout before subject keys had origins,
// worktrees/<owner>/<repo>/<number>, has the same depth, so it goes too.
func (l *Launcher) removeStaleWorktrees(active map[int64]core.SubjectKey) error {
	dataDir := l.Config().Cluster.DataDir
	busy := map[string]bool{}
	for _, key := range active {
		busy[WorktreeDir(dataDir, key)] = true
	}
	dirs, err := filepath.Glob(filepath.Join(worktreesDir(dataDir), "*", "*", "*"))
	if err != nil {
		return err
	}
	var errs []error
	for _, dir := range dirs {
		if fi, err := os.Lstat(dir); err == nil && fi.IsDir() && !busy[dir] {
			errs = append(errs, removeTree(dir))
		}
	}
	return errors.Join(errs...)
}

func (l *Launcher) runJobs(ctx context.Context, runID int64) ([]batchv1.Job, error) {
	list, err := l.Client.BatchV1().Jobs(l.Namespace).List(ctx, metav1.ListOptions{LabelSelector: Selector(RoleAgent, runID)})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

func (l *Launcher) deleteJob(ctx context.Context, name string) error {
	return DeleteJob(ctx, l.Client, l.Namespace, name)
}

func (l *Launcher) deleteToken(ctx context.Context, runID int64) error {
	err := l.Client.CoreV1().Secrets(l.Namespace).Delete(ctx, TokenSecretName(runID), metav1.DeleteOptions{})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// DeleteJob deletes a Job and, in the background, its pods; a Job already gone is
// not an error.
func DeleteJob(ctx context.Context, client kubernetes.Interface, namespace, name string) error {
	bg := metav1.DeletePropagationBackground
	err := client.BatchV1().Jobs(namespace).Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &bg})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// TokenSecretName is the run's token Secret.
func TokenSecretName(runID int64) string { return fmt.Sprintf("jingles-run-%d-token", runID) }

const maxName = 63

var nonAlnumRE = regexp.MustCompile(`[^a-z0-9]+`)

// JobName is a DNS-1123 name like jingles-pr-reviewer-blis-1234-ab12cd3-17 (at
// most 63 characters): the agent, the last part of the subject's id, its version,
// and the run. A subject without a version (an issue) has "tip". Only the agent
// and subject part is shortened, so the name stays unique per run.
func JobName(run core.Run) string {
	head := strings.ToLower(run.Version)
	if len(head) > 7 {
		head = head[:7]
	}
	if head == "" || nonAlnumRE.MatchString(head) {
		head = "tip"
	}
	suffix := fmt.Sprintf("-%s-%d", head, run.ID)
	id := run.Subject.ID[strings.LastIndexByte(run.Subject.ID, '/')+1:]
	middle := strings.Trim(nonAlnumRE.ReplaceAllString(strings.ToLower(run.Agent+"-"+id), "-"), "-")
	const prefix = "jingles-"
	if room := maxName - len(prefix) - len(suffix); len(middle) > room {
		middle = strings.TrimRight(middle[:max(room, 0)], "-")
	}
	if middle == "" {
		return prefix + suffix[1:]
	}
	return prefix + middle + suffix
}

var scriptNameRE = regexp.MustCompile(`^[-._a-zA-Z0-9]+$`)

// BuildRunJob is a run's Job. Both runtimes get the run dir, the pinned agents
// ConfigMap and the token Secret mounted read-only, the contract's env vars, and
// the LLM sidecar; neither gets a connection's token, a service account token,
// or any other Secret. Whatever code the run checks out comes from spec.Mounts
// and spec.Env, the subject's Workspace (a checkout source read-only, and for
// claude the worktree read/write); a run without them sees neither. claude runs
// jingles-agent-run; script runs the agent's code file on spec.Image.
func BuildRunJob(cfg *config.Config, spec core.LaunchSpec) (*batchv1.Job, error) {
	c := cfg.Cluster
	run := spec.Run
	if run.ID <= 0 || run.AgentsConfigMap == "" || spec.Image == "" {
		return nil, fmt.Errorf("run %d: launch needs a run id, a pinned agents ConfigMap, and an image", run.ID)
	}
	agentImage := cfg.Images["agent"]
	if agentImage == "" {
		return nil, errors.New("images.agent is not set")
	}
	proxyURL, err := withPort(c.ControllerInternalURL, c.APIProxyPort)
	if err != nil {
		return nil, err
	}
	res, err := Resources(c.AgentResources.Requests, c.AgentResources.Limits)
	if err != nil {
		return nil, fmt.Errorf("cluster.agent_resources: %w", err)
	}

	runDir := RunDir(c.DataDir, run.ID)
	env := map[string]string{
		core.EnvRunContext: filepath.Join(runDir, core.RunContextFile),
		core.EnvRunDir:     runDir,
		core.EnvProxyURL:   proxyURL,
		core.EnvConnection: run.Subject.Origin,
		core.EnvTokenFile:  TokenFile,
		core.EnvAgentsDir:  AgentsDir,
		config.EnvConfig:   filepath.Join(ConfigDir, "config.yaml"),
		"HOME":             AgentHome,
	}
	if spec.Model != "" {
		env[core.EnvModel] = spec.Model
	}
	paths := map[string]core.Mount{runDir: {Source: runDir}} // by pod path
	for _, m := range spec.Mounts {
		if m.Path == "" {
			m.Path = m.Source
		}
		paths[m.Path] = m
	}
	// Each connection's tools, read-only, first on the agent's PATH.
	var tools []core.RunTool
	var toolDirs []string
	for _, t := range spec.Tools {
		if !toolKeyRE.MatchString(t.Key) || !core.ValidOrigin(t.Conn) {
			return nil, fmt.Errorf("run %d: connection %q's tools are not pinned to a key", run.ID, t.Conn)
		}
		dir := filepath.Join(core.ToolsMountDir, t.Conn)
		paths[dir] = core.Mount{Source: filepath.Join(core.ToolsDir(core.AdapterCacheDir(c.DataDir, t.Conn)), t.Key), Path: dir, ReadOnly: true}
		toolDirs = append(toolDirs, dir)
		tools = append(tools, t.Tools...)
	}
	if len(tools) > 0 {
		b, err := json.Marshal(tools)
		if err != nil {
			return nil, err
		}
		env[core.EnvTools], env[core.EnvToolsPath] = string(b), strings.Join(toolDirs, ":")
	}
	if len(spec.SecretEnv) > 0 {
		env[core.EnvSecretEnv] = strings.Join(spec.SecretEnv, ",")
	}

	// Both runtimes start under jingles-agent-run, which always writes the result file.
	command := []string{"jingles-agent-run"}
	var readOnlyRoot bool
	agentsMode := int32(0o444)
	volumes := []corev1.Volume{DataVolume(c.PVC), EmptyDir("home", "", nil)}
	mounts := []corev1.VolumeMount{
		{Name: "config", MountPath: ConfigDir, ReadOnly: true},
		{Name: "agents", MountPath: AgentsDir, ReadOnly: true},
		{Name: "token", MountPath: TokenDir, ReadOnly: true},
		{Name: "home", MountPath: AgentHome},
	}
	switch spec.Runtime {
	case core.RuntimeClaude:
		env["GOPROXY"] = "off" // no module downloads from the agent; sandboxes build
		if spec.Sandbox {
			env[core.EnvSandboxURL] = c.ControllerInternalURL
		}
	case core.RuntimeScript:
		if !scriptNameRE.MatchString(spec.Script) || strings.HasPrefix(spec.Script, ".") {
			return nil, fmt.Errorf("run %d: script %q is not a file of the agents ConfigMap", run.ID, spec.Script)
		}
		// jingles-agent-run starts the code file through its #! line, in whatever
		// language the image provides.
		readOnlyRoot = true
		env["ANTHROPIC_BASE_URL"] = LLMURL
		env["TMPDIR"] = scratch
		volumes = append(volumes, EmptyDir("tmp", "", nil))
		mounts = append(mounts, corev1.VolumeMount{Name: "tmp", MountPath: scratch})
	default:
		return nil, fmt.Errorf("run %d: unknown runtime %q", run.ID, spec.Runtime)
	}
	// The engine's extra env never replaces the contract's.
	for k, v := range spec.Env {
		if _, ok := env[k]; !ok {
			env[k] = v
		}
	}
	for _, p := range slices.Sorted(maps.Keys(paths)) {
		m, err := PVCMount(c.DataDir, paths[p].Source, p, paths[p].ReadOnly)
		if err != nil {
			return nil, err
		}
		mounts = append(mounts, m)
	}
	volumes = append(volumes,
		corev1.Volume{Name: "config", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: c.ConfigMap}}}},
		corev1.Volume{Name: "agents", VolumeSource: corev1.VolumeSource{ConfigMap: &corev1.ConfigMapVolumeSource{
			LocalObjectReference: corev1.LocalObjectReference{Name: run.AgentsConfigMap}, DefaultMode: &agentsMode}}},
		// 0444: the kubelet mounts it owned by root, and the pod sets no fsGroup
		// (that would chown the PVC on every run), so the image's non-root user
		// needs other-read. Only the agent container mounts it.
		corev1.Volume{Name: "token", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
			SecretName: TokenSecretName(run.ID), DefaultMode: ptr(int32(0o444))}}},
	)

	container := corev1.Container{
		Name:            "agent",
		Image:           spec.Image,
		ImagePullPolicy: PullPolicy(spec.Image),
		Command:         command,
		Env:             envVars(env),
		VolumeMounts:    mounts,
		Resources:       res,
		SecurityContext: ContainerSecurity(readOnlyRoot),
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = time.Duration(cfg.Limits.AgentTimeout)
	}
	labels := Labels(RoleAgent, run.ID)
	labels[LabelRuntime] = string(spec.Runtime)
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: JobName(run), Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(0)),
			ActiveDeadlineSeconds:   ptr(int64(timeout.Seconds())),
			TTLSecondsAfterFinished: ptr(int32(time.Duration(c.JobTTL).Seconds())),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					InitContainers:               []corev1.Container{llmSidecar(agentImage, cfg.LLM.BaseURL)},
					Containers:                   []corev1.Container{container},
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           c.AgentServiceAccount,
					AutomountServiceAccountToken: ptr(false),
					EnableServiceLinks:           ptr(false),
					SecurityContext:              PodSecurity(),
					Volumes:                      volumes,
				},
			},
		},
	}, nil
}

// llmSidecar is jingles-llm-proxy as a native sidecar (an init container with
// restartPolicy Always): it starts, and passes its startup probe, before the run's
// container, and stops after it. LITELLM_KEY is in this container's env only.
func llmSidecar(image, upstream string) corev1.Container {
	return corev1.Container{
		Name:            llmProxyName,
		Image:           image,
		ImagePullPolicy: PullPolicy(image),
		Command:         []string{"jingles-llm-proxy"},
		RestartPolicy:   ptr(corev1.ContainerRestartPolicyAlways),
		Env: []corev1.EnvVar{
			{Name: core.EnvLLMUpstream, Value: upstream},
			{Name: core.EnvLiteLLMKey, ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: LiteLLMSecret}, Key: core.EnvLiteLLMKey}}},
		},
		StartupProbe: &corev1.Probe{
			ProbeHandler:     corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: llmProxyProbe}},
			PeriodSeconds:    1,
			FailureThreshold: 30,
			TimeoutSeconds:   3,
		},
		Resources:       llmProxyResources,
		SecurityContext: ContainerSecurity(true),
	}
}

// withPort is base with its port replaced: api-proxy is served by the same
// controller pod and Service as the sandbox API, on another port.
func withPort(base string, port int) (string, error) {
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("cluster.controller_internal_url %q: not a URL", base)
	}
	u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(port))
	return strings.TrimSuffix(u.String(), "/"), nil
}

// envVars sorts env, so specs are stable and comparable.
func envVars(env map[string]string) []corev1.EnvVar {
	out := make([]corev1.EnvVar, 0, len(env))
	for _, k := range slices.Sorted(maps.Keys(env)) {
		out = append(out, corev1.EnvVar{Name: k, Value: env[k]})
	}
	return out
}
