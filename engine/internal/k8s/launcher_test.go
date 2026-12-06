package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/jgchn/jingles/adapterkit/adaptertest"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/engine/internal/config"
)

var ctx = context.Background()

const (
	ns   = "jchen"
	repo = "inference-sim/inference-sim"
	sha  = "AB12CD3999000000000000000000000000000000"
)

func testConfig(t *testing.T, dataDir string) *config.Config {
	t.Helper()
	cfg, err := config.Parse(fmt.Appendf(nil, `
owner: jgchn
connections:
  fake:
    adapter: fake
    repos: [%s]
llm: { base_url: http://llm.example }
images: { agent: ghcr.io/jgchn/jingles:main, sandbox: ghcr.io/jgchn/jingles-sandbox:main }
cluster: { data_dir: %s }
`, repo, dataDir))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func claudeSpec() core.LaunchSpec {
	return core.LaunchSpec{
		Run: core.Run{ID: 17, Agent: "pr-reviewer", Subject: adaptertest.Key(adaptertest.KindItem, repo+"#1234"),
			Version: sha, AgentsConfigMap: "jingles-agents-5f7c9b"},
		Runtime: core.RuntimeClaude, Image: "ghcr.io/jgchn/jingles:main", Model: "opus-internal",
		Checkout: core.CheckoutRead, Sandbox: true, Token: "run-token-secret",
	}
}

func scriptSpec() core.LaunchSpec {
	return core.LaunchSpec{
		Run: core.Run{ID: 18, Agent: "pr-assigner", Subject: adaptertest.Key(adaptertest.KindItem, repo+"#1234"),
			Version: sha, AgentsConfigMap: "jingles-agents-5f7c9b"},
		Runtime: core.RuntimeScript, Image: "ghcr.io/jgchn/jingles-sandbox:main", Script: "assigner.py",
		Checkout: core.CheckoutRead, Token: "run-token-secret",
	}
}

// withCheckout adds what the GitHub adapter's Workspace adds for a checkout: the
// mirror read-only, and for claude the worktree read/write.
func withCheckout(spec core.LaunchSpec, dataDir string) core.LaunchSpec {
	m := filepath.Join(dataDir, "mirrors", repo+".git")
	spec.Env = map[string]string{"JINGLES_MIRROR": m, "JINGLES_CHECKOUT_REF": "refs/pull/1234/head"}
	spec.Mounts = []core.Mount{{Source: m, ReadOnly: true}}
	if spec.Runtime == core.RuntimeClaude {
		wt := WorktreeDir(dataDir, spec.Run.Subject)
		spec.Env[core.EnvWorktree] = wt
		spec.Mounts = append(spec.Mounts, core.Mount{Source: wt})
	}
	return spec
}

func build(t *testing.T, cfg *config.Config, spec core.LaunchSpec) (*batchv1.Job, *corev1.PodSpec) {
	t.Helper()
	job, err := BuildRunJob(cfg, spec)
	if err != nil {
		t.Fatal(err)
	}
	return job, &job.Spec.Template.Spec
}

func envOf(c corev1.Container) map[string]corev1.EnvVar {
	m := map[string]corev1.EnvVar{}
	for _, e := range c.Env {
		m[e.Name] = e
	}
	return m
}

func volumesOf(pod *corev1.PodSpec) map[string]corev1.Volume {
	m := map[string]corev1.Volume{}
	for _, v := range pod.Volumes {
		m[v.Name] = v
	}
	return m
}

// pvcMounts maps each PVC subPath to whether it is read-only.
func pvcMounts(t *testing.T, dataDir string, c corev1.Container) map[string]bool {
	t.Helper()
	m := map[string]bool{}
	for _, vm := range c.VolumeMounts {
		if vm.Name != dataVolume {
			continue
		}
		if vm.SubPath == "" || vm.MountPath != filepath.Join(dataDir, vm.SubPath) {
			t.Errorf("PVC mount %+v: want a subPath at the same path", vm)
		}
		m[vm.SubPath] = vm.ReadOnly
	}
	return m
}

func TestJobName(t *testing.T) {
	run := claudeSpec().Run
	if got := JobName(run); got != "jingles-pr-reviewer-inference-sim-1234-ab12cd3-17" {
		t.Errorf("JobName = %s", got)
	}
	issue := core.Run{ID: 2, Agent: "issue-reviewer", Subject: adaptertest.Key(adaptertest.KindNote, "o/x#1")}
	if got := JobName(issue); got != "jingles-issue-reviewer-x-1-tip-2" {
		t.Errorf("JobName(issue) = %s", got)
	}
	long := core.Run{ID: 123456, Agent: "pr-reviewer", Version: strings.Repeat("f", 40),
		Subject: adaptertest.Key(adaptertest.KindItem, "org/My_Very.Long"+strings.Repeat("-repo", 20)+"#98765")}
	name := JobName(long)
	if len(name) > 63 || !strings.HasSuffix(name, "-fffffff-123456") || strings.Contains(name, "--") ||
		strings.TrimLeft(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
		t.Errorf("JobName(long) = %s", name)
	}
}

func TestClaudeJobSpec(t *testing.T) {
	dataDir := t.TempDir()
	cfg := testConfig(t, dataDir)
	spec := withCheckout(claudeSpec(), dataDir)
	job, pod := build(t, cfg, spec)

	if *job.Spec.ActiveDeadlineSeconds != 3600 || *job.Spec.TTLSecondsAfterFinished != 3600 || *job.Spec.BackoffLimit != 0 {
		t.Errorf("job spec = %+v", job.Spec)
	}
	spec.Timeout = 5 * time.Minute
	if j, _ := build(t, cfg, spec); *j.Spec.ActiveDeadlineSeconds != 300 {
		t.Errorf("timeout not applied: %d", *j.Spec.ActiveDeadlineSeconds)
	}
	if *pod.AutomountServiceAccountToken || *pod.EnableServiceLinks || pod.ServiceAccountName != "jingles-agent" ||
		pod.RestartPolicy != corev1.RestartPolicyNever {
		t.Errorf("pod = %+v", pod)
	}
	// deploy/base/networkpolicies.yaml selects agent pods by these two labels.
	for _, l := range []map[string]string{job.Labels, job.Spec.Template.Labels} {
		if l[LabelApp] != "jingles" || l[LabelRole] != "agent" || l[LabelRunID] != "17" || l[LabelRuntime] != "claude" {
			t.Errorf("labels = %v", l)
		}
	}
	if !*pod.SecurityContext.RunAsNonRoot || pod.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod security = %+v", pod.SecurityContext)
	}

	c := pod.Containers[0]
	if len(pod.Containers) != 1 || c.Command[0] != "jingles-agent-run" || c.Image != spec.Image || c.ImagePullPolicy != corev1.PullAlways {
		t.Errorf("container = %+v", c)
	}
	sc := c.SecurityContext
	if *sc.AllowPrivilegeEscalation || *sc.ReadOnlyRootFilesystem || sc.Capabilities.Drop[0] != "ALL" {
		t.Errorf("container security = %+v", sc)
	}
	if c.Resources.Limits.Memory().String() != "4Gi" || c.Resources.Requests.Cpu().String() != "500m" {
		t.Errorf("resources = %+v", c.Resources)
	}

	env := envOf(c)
	runDir := filepath.Join(dataDir, "runs", "17")
	want := map[string]string{
		core.EnvRunContext: filepath.Join(runDir, core.RunContextFile),
		core.EnvRunDir:     runDir,
		core.EnvWorktree:   WorktreeDir(dataDir, spec.Run.Subject),
		core.EnvProxyURL:   "http://jingles-controller-internal:8082",
		core.EnvSandboxURL: "http://jingles-controller-internal:8081",
		core.EnvTokenFile:  "/var/run/jingles/token",
		core.EnvAgentsDir:  AgentsDir,
		"JINGLES_MIRROR":   filepath.Join(dataDir, "mirrors", repo+".git"),
		core.EnvModel:      "opus-internal",
		"HOME":             AgentHome,
		"GOPROXY":          "off",
	}
	for k, v := range want {
		if env[k].Value != v {
			t.Errorf("env %s = %q, want %q", k, env[k].Value, v)
		}
	}
	noGitHubToken(t, pod)

	mounts := pvcMounts(t, dataDir, c)
	wantMounts := map[string]bool{"worktrees/fake/item/" + url.PathEscape(repo+"#1234"): false, "runs/17": false, "mirrors/" + repo + ".git": true}
	if fmt.Sprint(mounts) != fmt.Sprint(wantMounts) {
		t.Errorf("PVC mounts = %v, want %v", mounts, wantMounts)
	}
	vols := volumesOf(pod)
	if vols["data"].PersistentVolumeClaim.ClaimName != "jingles-data" {
		t.Errorf("data volume = %+v", vols["data"])
	}
	if cm := vols["agents"].ConfigMap; cm == nil || cm.Name != "jingles-agents-5f7c9b" || *cm.DefaultMode != 0o444 {
		t.Errorf("agents volume = %+v", vols["agents"])
	}
	if cm := vols["config"].ConfigMap; cm == nil || cm.Name != "jingles-config" {
		t.Errorf("config volume = %+v", vols["config"])
	}
	if _, ok := vols["shm"]; ok {
		t.Error("the token is read from its Secret mount; no shm copy")
	}
	tokenMounted(t, pod, c)
	byPath := map[string]corev1.VolumeMount{}
	for _, m := range c.VolumeMounts {
		byPath[m.MountPath] = m
	}
	if m := byPath[AgentsDir]; m.Name != "agents" || !m.ReadOnly {
		t.Errorf("agents mount = %+v", m)
	}
	if m := byPath[ConfigDir]; m.Name != "config" || !m.ReadOnly || m.SubPath != "" {
		t.Errorf("config mount = %+v (a subPath would stop reloads)", m)
	}
	if byPath[AgentHome].Name != "home" {
		t.Errorf("mounts = %v", byPath)
	}
}

// noGitHubToken checks that no container gets a GitHub token or any Secret but the
// run token and, in the sidecar only, the LiteLLM key.
func noGitHubToken(t *testing.T, pod *corev1.PodSpec) {
	t.Helper()
	b, _ := json.Marshal(pod)
	for _, bad := range []string{"GITHUB", "jingles-github", "GH_TOKEN", "SLACK"} {
		if strings.Contains(string(b), bad) {
			t.Errorf("pod spec mentions %s", bad)
		}
	}
	for _, c := range append(pod.InitContainers, pod.Containers...) {
		if len(c.EnvFrom) > 0 {
			t.Errorf("%s has envFrom", c.Name)
		}
		for _, e := range c.Env {
			if e.ValueFrom != nil && (c.Name != llmProxyName || e.Name != core.EnvLiteLLMKey) {
				t.Errorf("%s env %s comes from %+v", c.Name, e.Name, e.ValueFrom)
			}
		}
	}
	var secrets []string
	for _, v := range pod.Volumes {
		if v.Secret != nil {
			secrets = append(secrets, v.Secret.SecretName)
		}
		if v.Projected != nil {
			t.Errorf("projected volume %s", v.Name)
		}
	}
	if len(secrets) != 1 || secrets[0] != TokenSecretName(17) && secrets[0] != TokenSecretName(18) {
		t.Errorf("secret volumes = %v", secrets)
	}
}

func tokenMounted(t *testing.T, pod *corev1.PodSpec, c corev1.Container) {
	t.Helper()
	tok := volumesOf(pod)["token"].Secret
	if tok == nil || *tok.DefaultMode != 0o444 {
		t.Fatalf("token volume = %+v", tok)
	}
	var found bool
	for _, m := range c.VolumeMounts {
		if m.Name == "token" {
			found = m.MountPath == TokenDir && m.ReadOnly && filepath.Join(m.MountPath, tokenKey) == envOf(c)[core.EnvTokenFile].Value
		}
	}
	if !found {
		t.Errorf("token not mounted at $%s", core.EnvTokenFile)
	}
}

func TestClaudeWithoutCheckoutOrSandbox(t *testing.T) {
	dataDir := t.TempDir()
	spec := claudeSpec()
	spec.Checkout, spec.Sandbox = core.CheckoutNone, false
	_, pod := build(t, testConfig(t, dataDir), spec)
	c := pod.Containers[0]
	if m := pvcMounts(t, dataDir, c); fmt.Sprint(m) != "map[runs/17:false]" {
		t.Errorf("PVC mounts = %v", m)
	}
	env := envOf(c)
	for _, k := range []string{core.EnvWorktree, core.EnvSandboxURL, "JINGLES_MIRROR"} {
		if _, ok := env[k]; ok {
			t.Errorf("%s set without a checkout or sandbox", k)
		}
	}
}

func TestLiteLLMKeyIsOnlyInTheSidecar(t *testing.T) {
	cfg := testConfig(t, t.TempDir())
	for _, spec := range []core.LaunchSpec{claudeSpec(), scriptSpec()} {
		_, pod := build(t, cfg, spec)
		if len(pod.InitContainers) != 1 {
			t.Fatalf("init containers = %v", pod.InitContainers)
		}
		p := pod.InitContainers[0]
		if *p.RestartPolicy != corev1.ContainerRestartPolicyAlways || p.Command[0] != "jingles-llm-proxy" ||
			p.Image != cfg.Images["agent"] || len(p.VolumeMounts) != 0 || !*p.SecurityContext.ReadOnlyRootFilesystem {
			t.Errorf("sidecar = %+v", p)
		}
		probe := p.StartupProbe.Exec.Command
		if fmt.Sprint(probe) != "[jingles-llm-proxy --check]" {
			t.Errorf("probe = %v", probe)
		}
		if p.Resources.Limits.Memory().String() != "256Mi" || p.Resources.Limits.Cpu().String() != "500m" {
			t.Errorf("sidecar resources = %+v", p.Resources)
		}
		env := envOf(p)
		if env[core.EnvLLMUpstream].Value != "http://llm.example" || env["LITELLM_KEY"].ValueFrom.SecretKeyRef.Name != "jingles-litellm" {
			t.Errorf("sidecar env = %v", env)
		}
		b, _ := json.Marshal(pod.Containers[0])
		if strings.Contains(string(b), "LITELLM") || strings.Contains(string(b), "jingles-litellm") {
			t.Errorf("the %s container sees the LiteLLM key", spec.Runtime)
		}
	}
}

func TestScriptJobSpec(t *testing.T) {
	dataDir := t.TempDir()
	spec := withCheckout(scriptSpec(), dataDir)
	job, pod := build(t, testConfig(t, dataDir), spec)
	c := pod.Containers[0]
	if c.Image != spec.Image || len(c.Command) != 1 || c.Command[0] != "jingles-agent-run" {
		t.Errorf("container = %+v", c)
	}
	if job.Labels[LabelRole] != "agent" || job.Labels[LabelRuntime] != "script" || job.Spec.Template.Labels[LabelApp] != "jingles" {
		t.Errorf("labels = %v", job.Labels)
	}
	if !*c.SecurityContext.ReadOnlyRootFilesystem || *pod.AutomountServiceAccountToken {
		t.Error("script pod is not locked down")
	}
	// The mirror read-only, the run dir, and no worktree.
	if m := pvcMounts(t, dataDir, c); fmt.Sprint(m) != fmt.Sprint(map[string]bool{"mirrors/" + repo + ".git": true, "runs/18": false}) {
		t.Errorf("PVC mounts = %v", m)
	}
	env := envOf(c)
	if _, ok := env[core.EnvWorktree]; ok {
		t.Error("script got a worktree")
	}
	if _, ok := env[core.EnvSandboxURL]; ok {
		t.Error("script got the sandbox")
	}
	if env[core.EnvProxyURL].Value == "" || env["ANTHROPIC_BASE_URL"].Value != LLMURL || env[core.EnvRunContext].Value == "" {
		t.Errorf("env = %v", env)
	}
	if cm := volumesOf(pod)["agents"].ConfigMap; cm.Name != "jingles-agents-5f7c9b" || *cm.DefaultMode != 0o444 {
		t.Errorf("agents volume = %+v", cm)
	}
	noGitHubToken(t, pod)
	tokenMounted(t, pod, c)

	spec = scriptSpec()
	spec.Checkout = core.CheckoutNone
	_, pod = build(t, testConfig(t, dataDir), spec)
	if m := pvcMounts(t, dataDir, pod.Containers[0]); fmt.Sprint(m) != "map[runs/18:false]" {
		t.Errorf("without checkout: %v", m)
	}
}

func TestExtraEnvNeverReplacesTheContract(t *testing.T) {
	spec := claudeSpec()
	spec.Env = map[string]string{core.EnvTokenFile: "/elsewhere", "EXTRA": "x"}
	_, pod := build(t, testConfig(t, t.TempDir()), spec)
	env := envOf(pod.Containers[0])
	if env[core.EnvTokenFile].Value != TokenFile || env["EXTRA"].Value != "x" {
		t.Errorf("env = %v", env)
	}
}

func TestBuildRefuses(t *testing.T) {
	cfg := testConfig(t, t.TempDir())
	for name, mod := range map[string]func(*core.LaunchSpec){
		"no configmap":   func(s *core.LaunchSpec) { s.Run.AgentsConfigMap = "" },
		"no image":       func(s *core.LaunchSpec) { s.Image = "" },
		"script path":    func(s *core.LaunchSpec) { s.Script = "../x.py" },
		"script dotfile": func(s *core.LaunchSpec) { s.Script = "..data" },
		"no script":      func(s *core.LaunchSpec) { s.Script = "" },
		"runtime":        func(s *core.LaunchSpec) { s.Runtime = "wasm" },
	} {
		spec := scriptSpec()
		mod(&spec)
		if _, err := BuildRunJob(cfg, spec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func newLauncher(t *testing.T, objs ...runtime.Object) (*Launcher, *fake.Clientset, string) {
	t.Helper()
	dataDir := t.TempDir()
	cfg := testConfig(t, dataDir)
	client := fake.NewClientset(objs...)
	return &Launcher{Client: client, Namespace: ns, Config: func() *config.Config { return cfg }}, client, dataDir
}

func TestLaunchCreatesTheJobAndTokenSecret(t *testing.T) {
	l, client, dataDir := newLauncher(t)
	spec := withCheckout(claudeSpec(), dataDir)
	if err := l.Launch(ctx, spec); err != nil {
		t.Fatal(err)
	}
	job, err := client.BatchV1().Jobs(ns).Get(ctx, JobName(spec.Run), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s, err := client.CoreV1().Secrets(ns).Get(ctx, TokenSecretName(17), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if string(s.Data[tokenKey]) != spec.Token || s.Labels[LabelRole] != string(RoleRunToken) ||
		len(s.OwnerReferences) != 1 || s.OwnerReferences[0].Name != job.Name || s.OwnerReferences[0].Kind != "Job" {
		t.Errorf("secret = %+v", s)
	}
	for _, d := range []string{RunDir(dataDir, 17), WorktreeDir(dataDir, spec.Run.Subject)} {
		if fi, err := os.Stat(d); err != nil || !fi.IsDir() {
			t.Errorf("%s not created: %v", d, err)
		}
	}
	// A Job created before a crash is adopted, and the Secret refreshed.
	spec.Token = "new-token"
	if err := l.Launch(ctx, spec); err != nil {
		t.Fatal(err)
	}
	s, _ = client.CoreV1().Secrets(ns).Get(ctx, TokenSecretName(17), metav1.GetOptions{})
	if string(s.Data[tokenKey]) != "new-token" {
		t.Errorf("token = %s", s.Data[tokenKey])
	}
	spec.Token = ""
	spec.Run.ID = 30
	if err := l.Launch(ctx, spec); err == nil {
		t.Error("launched without a token")
	}
	if jobs, _ := l.runJobs(ctx, 30); len(jobs) != 0 {
		t.Error("the Job of a failed launch was left behind")
	}
}

func TestPhase(t *testing.T) {
	cond := func(typ batchv1.JobConditionType, reason string) batchv1.JobStatus {
		return batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: typ, Status: corev1.ConditionTrue, Reason: reason}}}
	}
	for _, tc := range []struct {
		name   string
		status *batchv1.JobStatus
		want   core.JobPhase
	}{
		{"missing", nil, core.JobMissing},
		{"pending", &batchv1.JobStatus{Active: 1}, core.JobPending},
		{"running", &batchv1.JobStatus{Active: 1, Ready: ptr(int32(1))}, core.JobRunning},
		{"succeeded", ptr(cond(batchv1.JobComplete, "")), core.JobSucceeded},
		{"failed", ptr(cond(batchv1.JobFailed, "BackoffLimitExceeded")), core.JobFailed},
		{"deadline", ptr(cond(batchv1.JobFailed, batchv1.JobReasonDeadlineExceeded)), core.JobFailed},
		{"failed count", &batchv1.JobStatus{Failed: 1}, core.JobFailed},
	} {
		var objs []runtime.Object
		if tc.status != nil {
			objs = append(objs, &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: ns, Labels: Labels(RoleAgent, 5)},
				Status:     *tc.status})
		}
		l, _, _ := newLauncher(t, objs...)
		if got, err := l.Phase(ctx, 5); err != nil || got != tc.want {
			t.Errorf("%s: Phase = %s, %v", tc.name, got, err)
		}
	}
}

func TestCancelDeletesTheJobAndSecret(t *testing.T) {
	l, client, dataDir := newLauncher(t)
	if err := l.Launch(ctx, withCheckout(claudeSpec(), dataDir)); err != nil {
		t.Fatal(err)
	}
	for range 2 { // the second finds nothing, which is fine
		if err := l.Cancel(ctx, 17); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := l.Phase(ctx, 17); got != core.JobMissing {
		t.Errorf("phase after cancel = %s", got)
	}
	if _, err := client.CoreV1().Secrets(ns).Get(ctx, TokenSecretName(17), metav1.GetOptions{}); err == nil {
		t.Error("token Secret left")
	}
}

func TestCleanupRemovesTheSecretCacheAndWorktree(t *testing.T) {
	l, client, dataDir := newLauncher(t)
	spec := withCheckout(claudeSpec(), dataDir)
	if err := l.Launch(ctx, spec); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{GoModCache(dataDir, 17), filepath.Join(WorktreeDir(dataDir, spec.Run.Subject), ".git")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Cleanup(ctx, spec.Run); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CoreV1().Secrets(ns).Get(ctx, TokenSecretName(17), metav1.GetOptions{}); err == nil {
		t.Error("token Secret left")
	}
	if _, err := os.Stat(RunCacheDir(dataDir, 17)); !os.IsNotExist(err) {
		t.Error("cache left")
	}
	if _, err := os.Stat(WorktreeDir(dataDir, spec.Run.Subject)); !os.IsNotExist(err) {
		t.Error("worktree left")
	}
}

func TestReconcileAfterRestart(t *testing.T) {
	job := func(name string, role Role, id int64) *batchv1.Job {
		return &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns, Labels: Labels(role, id)}}
	}
	secret := func(id int64) *corev1.Secret {
		return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: TokenSecretName(id), Namespace: ns, Labels: Labels(RoleRunToken, id)}}
	}
	done := job("done", RoleAgent, 3)
	done.Status = batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}
	l, client, dataDir := newLauncher(t,
		job("alive", RoleAgent, 1), done, job("sb", RoleSandbox, 1), job("deps", RoleDeps, 1),
		secret(1), secret(3), secret(99))
	for _, id := range []int64{1, 3, 99} {
		if err := os.MkdirAll(RunCacheDir(dataDir, id), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	busy, idle := adaptertest.Key(adaptertest.KindItem, repo+"#1"), adaptertest.Key(adaptertest.KindItem, repo+"#2")
	for _, key := range []core.SubjectKey{busy, idle} {
		if err := os.MkdirAll(WorktreeDir(dataDir, key), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	phases, err := l.AgentJobs(ctx)
	if err != nil || len(phases) != 2 || phases[1] != core.JobPending || phases[3] != core.JobSucceeded {
		t.Errorf("AgentJobs = %v, %v", phases, err)
	}
	if err := l.Reconcile(ctx, map[int64]core.SubjectKey{1: busy}); err != nil {
		t.Fatal(err)
	}
	jobs, _ := client.BatchV1().Jobs(ns).List(ctx, metav1.ListOptions{})
	var names []string
	for _, j := range jobs.Items {
		names = append(names, j.Name)
	}
	if fmt.Sprint(names) != "[alive done]" {
		t.Errorf("jobs left = %v (agent Jobs stay; sandbox and deps go)", names)
	}
	secrets, _ := client.CoreV1().Secrets(ns).List(ctx, metav1.ListOptions{})
	if len(secrets.Items) != 1 || secrets.Items[0].Name != TokenSecretName(1) {
		t.Errorf("secrets left = %v", secrets.Items)
	}
	entries, _ := os.ReadDir(filepath.Dir(RunCacheDir(dataDir, 1)))
	if len(entries) != 1 || entries[0].Name() != "1" {
		t.Errorf("caches left = %v", entries)
	}
	if _, err := os.Stat(WorktreeDir(dataDir, busy)); err != nil {
		t.Error("the worktree of a subject with an active run was removed")
	}
	if _, err := os.Stat(WorktreeDir(dataDir, idle)); !os.IsNotExist(err) {
		t.Error("a worktree with no run on its subject was left")
	}
}

func TestRemoveRunCacheNeverChmodsThroughASymlink(t *testing.T) {
	dataDir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("x"), 0o400); err != nil {
		t.Fatal(err)
	}
	mod := filepath.Join(GoModCache(dataDir, 99), "m@v1")
	if err := os.MkdirAll(mod, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(mod, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mod, "f.go"), nil, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(mod, 0o555); err != nil {
		t.Fatal(err)
	}
	if err := RemoveRunCache(dataDir, 99); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(RunCacheDir(dataDir, 99)); !os.IsNotExist(err) {
		t.Error("cache left")
	}
	if fi, err := os.Stat(outside); err != nil || fi.Mode().Perm() != 0o400 {
		t.Errorf("symlink target = %v, %v", fi.Mode(), err)
	}
	if err := RemoveRunCache(dataDir, 100); err != nil {
		t.Errorf("a missing cache: %v", err)
	}
}

func TestPullPolicyTrustsOnlyImmutableImages(t *testing.T) {
	for image, want := range map[string]corev1.PullPolicy{
		"ghcr.io/jgchn/jingles:main":                              corev1.PullAlways,
		"ghcr.io/jgchn/jingles:latest":                            corev1.PullAlways,
		"ghcr.io/jgchn/jingles:abc1234":                           corev1.PullAlways,
		"ghcr.io/jgchn/jingles:" + strings.Repeat("a", 40):        corev1.PullIfNotPresent,
		"registry:5000/jingles@sha256:" + strings.Repeat("b", 64): corev1.PullIfNotPresent,
	} {
		if got := PullPolicy(image); got != want {
			t.Errorf("PullPolicy(%s) = %s", image, got)
		}
	}
}

func TestPVCMountStaysUnderTheDataDir(t *testing.T) {
	for _, p := range []string{"/data", "/elsewhere/x", "/data/../x"} {
		if _, err := PVCMount("/data", p, "", true); err == nil {
			t.Errorf("PVCMount(%s) accepted", p)
		}
	}
}

// A run's tools are pinned to the connection's current build at launch, mounted
// read-only from the PVC, and listed in the env; tools not built yet wait.
func TestLaunchTools(t *testing.T) {
	l, client, dataDir := newLauncher(t)
	spec := claudeSpec()
	spec.Tools = []core.ToolMount{{Conn: "fake", Tools: []core.RunTool{{Name: "x-tool", Allow: []string{"Bash(x-tool *)"}}}}}
	spec.SecretEnv = []string{"A_PASSWORD", "B_PASSWORD"}
	if err := l.Launch(ctx, spec); !errors.Is(err, core.ErrNotReady) {
		t.Fatalf("launch before the tools are built: %v", err)
	}
	if jobs, _ := l.runJobs(ctx, spec.Run.ID); len(jobs) != 0 {
		t.Fatal("launched a Job without its tools")
	}
	root := core.ToolsDir(core.AdapterCacheDir(dataDir, "fake"))
	if err := os.MkdirAll(filepath.Join(root, "ab12"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("ab12", filepath.Join(root, core.ToolsCurrent)); err != nil {
		t.Fatal(err)
	}
	if err := l.Launch(ctx, spec); err != nil {
		t.Fatal(err)
	}
	job, err := client.BatchV1().Jobs(ns).Get(ctx, JobName(spec.Run), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c := job.Spec.Template.Spec.Containers[0]
	var found bool
	for _, vm := range c.VolumeMounts {
		if vm.MountPath == "/opt/jingles/tools/fake" {
			found = vm.ReadOnly && vm.Name == dataVolume && vm.SubPath == "cache/adapters/fake/tools/ab12"
		}
	}
	if !found {
		t.Errorf("no read-only tools mount: %+v", c.VolumeMounts)
	}
	env := envOf(c)
	if env[core.EnvTools].Value != `[{"name":"x-tool","allow":["Bash(x-tool *)"]}]` || env[core.EnvToolsPath].Value != "/opt/jingles/tools/fake" ||
		env[core.EnvSecretEnv].Value != "A_PASSWORD,B_PASSWORD" {
		t.Errorf("env %v %v %v", env[core.EnvTools], env[core.EnvToolsPath], env[core.EnvSecretEnv])
	}
	if _, err := BuildRunJob(testConfig(t, dataDir), spec); err == nil {
		t.Error("built a Job whose tools are not pinned")
	}
	spec.Tools[0].Key = "../x"
	if _, err := PinTools(dataDir, spec.Tools); err == nil {
		t.Error("pinned a key outside the tools dir")
	}
}
