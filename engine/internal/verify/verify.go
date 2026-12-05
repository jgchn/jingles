// Package verify runs a verify: scope's script (generic-agents.md Part 5) in a
// sandbox-style Job: the run's repo mirror mounted read-only, no network (the
// sandbox role's NetworkPolicy), no token, and no service account token. The
// script's exit code is the answer. One Job per call; the warm pool the design
// describes is left for later.
package verify

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/adapter/github/ghapi"
	"github.com/jgchn/jingles/engine/internal/adapter/github/mirror"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/k8s"
)

const (
	// MirrorPath is where the script finds the repo, as in the design's example.
	MirrorPath = "/mirror"
	// Deadline bounds one verify Job; a check of git ancestry takes seconds.
	Deadline = 2 * time.Minute
	// waitGrace covers scheduling beyond the Job's own deadline.
	waitGrace = time.Minute
	scratch   = "/tmp"
)

// Verifier implements ghapi.Verifier with one Job per call.
type Verifier struct {
	Client    kubernetes.Interface
	Namespace string
	Config    func() *config.Config
	Poll      time.Duration // how often the Job is checked; 0 means a second

	seq atomic.Int64
}

var _ ghapi.Verifier = (*Verifier)(nil)

// Verify runs v's script for run with env (already shape-checked) and reports
// whether it exited 0. A Job that hit its deadline or could not run is an error,
// not a no, so the scope refuses with the reason.
func (v *Verifier) Verify(ctx context.Context, run *core.Run, spec config.Verify, env map[string]string) (bool, error) {
	cfg := v.Config()
	job, err := BuildJob(cfg, run, spec, env, fmt.Sprintf("jingles-verify-%d-%d", run.ID, v.seq.Add(1)))
	if err != nil {
		return false, err
	}
	jobs := v.Client.BatchV1().Jobs(v.Namespace)
	if _, err := jobs.Create(ctx, job, metav1.CreateOptions{}); err != nil {
		return false, fmt.Errorf("creating verify Job: %w", err)
	}
	defer k8s.DeleteJob(context.WithoutCancel(ctx), v.Client, v.Namespace, job.Name)

	poll := v.Poll
	if poll <= 0 {
		poll = time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, Deadline+waitGrace)
	defer cancel()
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		got, err := jobs.Get(ctx, job.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, errors.New("verify Job vanished")
		}
		if err == nil {
			switch phase, deadline := k8s.JobDone(got); {
			case phase == core.JobSucceeded:
				return true, nil
			case phase == core.JobFailed && deadline:
				return false, fmt.Errorf("verify script ran past %s", Deadline)
			case phase == core.JobFailed:
				return false, nil
			}
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("waiting for the verify Job: %w", ctx.Err())
		case <-t.C:
		}
	}
}

// BuildJob is the verify Job: the script under sh on the configured image, with
// the mirror read-only and a scratch tmpfs, as the sandbox role.
func BuildJob(cfg *config.Config, run *core.Run, spec config.Verify, env map[string]string, name string) (*batchv1.Job, error) {
	c := cfg.Cluster
	key := spec.Image
	if key == "" {
		key = "sandbox"
	}
	image := cfg.Images[key]
	if image == "" {
		return nil, fmt.Errorf("images.%s is not set", key)
	}
	res, err := k8s.Resources(c.SandboxResources.Requests, c.SandboxResources.Limits)
	if err != nil {
		return nil, fmt.Errorf("cluster.sandbox_resources: %w", err)
	}
	m, err := k8s.PVCMount(c.DataDir, mirror.Dir(c.DataDir, ghclient.RefOf(run.Subject).Repo), MirrorPath, true)
	if err != nil {
		return nil, err
	}
	var vars []corev1.EnvVar
	for _, k := range slices.Sorted(maps.Keys(env)) {
		vars = append(vars, corev1.EnvVar{Name: k, Value: env[k]})
	}
	vars = append(vars, corev1.EnvVar{Name: "HOME", Value: scratch}, corev1.EnvVar{Name: "TMPDIR", Value: scratch})
	labels := k8s.Labels(k8s.RoleSandbox, run.ID)
	deadline := int64(Deadline.Seconds())
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec: batchv1.JobSpec{
			BackoffLimit:            ptr(int32(0)),
			ActiveDeadlineSeconds:   &deadline,
			TTLSecondsAfterFinished: ptr(int32(time.Duration(c.JobTTL).Seconds())),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name:            "verify",
						Image:           image,
						ImagePullPolicy: k8s.PullPolicy(image),
						Command:         []string{"sh", "-c", spec.Script},
						Env:             vars,
						WorkingDir:      scratch,
						VolumeMounts:    []corev1.VolumeMount{m, {Name: "tmp", MountPath: scratch}},
						Resources:       res,
						SecurityContext: k8s.ContainerSecurity(true),
					}},
					RestartPolicy:                corev1.RestartPolicyNever,
					ServiceAccountName:           c.AgentServiceAccount,
					AutomountServiceAccountToken: ptr(false),
					EnableServiceLinks:           ptr(false),
					SecurityContext:              k8s.PodSecurity(),
					Volumes:                      []corev1.Volume{k8s.DataVolume(c.PVC), k8s.EmptyDir("tmp", "", nil)},
				},
			},
		},
	}, nil
}

func ptr[T any](v T) *T { return &v }
