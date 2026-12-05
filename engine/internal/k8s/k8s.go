// Package k8s runs the engine's pods: the run Job launcher (core.Launcher), and
// discovery and retention of the agents ConfigMaps. It also holds the labels,
// paths, and pod settings the sandbox API shares.
package k8s

import (
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/jgchn/jingles/engine/internal/core"
)

// Labels. The NetworkPolicies in deploy/ select pods by LabelApp and LabelRole.
const (
	LabelApp   = "app.kubernetes.io/name"
	AppName    = "jingles"
	LabelRole  = "jingles.io/role"
	LabelRunID = "jingles.io/run-id"
	// LabelRuntime tells a script pod from a claude pod; both are RoleAgent, so the
	// same egress policy applies.
	LabelRuntime = "jingles.io/runtime"
)

// Role is what a pod is for; each role has its own NetworkPolicy.
type Role string

const (
	RoleAgent   Role = "agent"
	RoleSandbox Role = "sandbox"
	RoleDeps    Role = "deps"
	// RoleRunToken marks per-run token Secrets. It selects no pods.
	RoleRunToken Role = "run-token"
)

// Labels are the labels of a run's object in role.
func Labels(role Role, runID int64) map[string]string {
	return map[string]string{LabelApp: AppName, LabelRole: string(role), LabelRunID: strconv.FormatInt(runID, 10)}
}

// Selector selects every object in role, or one run's when runID > 0.
func Selector(role Role, runID int64) string {
	s := fmt.Sprintf("%s=%s,%s=%s", LabelApp, AppName, LabelRole, role)
	if runID > 0 {
		s += fmt.Sprintf(",%s=%d", LabelRunID, runID)
	}
	return s
}

// Paths on the PVC, under cluster.data_dir.

// RunDir is a run's directory, shared by its pod and the controller.
func RunDir(dataDir string, runID int64) string {
	return filepath.Join(RunsDir(dataDir), strconv.FormatInt(runID, 10))
}

// WorktreeDir is a subject's checkout, worktrees/<origin>/<kind>/<id>. The id is
// escaped into one path element, since its form is its origin's.
func WorktreeDir(dataDir string, key core.SubjectKey) string {
	return filepath.Join(worktreesDir(dataDir), key.Origin, string(key.Kind), url.PathEscape(key.ID))
}

func worktreesDir(dataDir string) string { return filepath.Join(dataDir, "worktrees") }

// RunCacheDir is a run's own dependency cache: go/ (GOMODCACHE), npm/ (npm's
// download cache), and node_modules/<dir>/node_modules for each npm project. Only
// the run's deps Job writes it; its sandboxes mount it read-only. No cache is
// shared between runs, so one PR cannot plant modules for another.
func RunCacheDir(dataDir string, runID int64) string {
	return filepath.Join(dataDir, "cache", "runs", strconv.FormatInt(runID, 10))
}

// GoModCache is the run's GOMODCACHE.
func GoModCache(dataDir string, runID int64) string {
	return filepath.Join(RunCacheDir(dataDir, runID), "go")
}

// RunsDir holds every run's RunDir.
func RunsDir(dataDir string) string { return filepath.Join(dataDir, "runs") }

// RemoveRunDir deletes a run's dir, transcript included, once retention is done
// with it.
func RemoveRunDir(dataDir string, runID int64) error { return removeTree(RunDir(dataDir, runID)) }

// RemoveRunCache deletes a run's cache.
func RemoveRunCache(dataDir string, runID int64) error {
	return removeTree(RunCacheDir(dataDir, runID))
}

// RemoveWorktree deletes a subject's checkout once no run is on it. Every run clones
// a fresh one and a finished run's commits are in its bundle, so nothing is lost;
// kept, one full clone per issue filled the PVC.
func RemoveWorktree(dataDir string, key core.SubjectKey) error {
	return removeTree(WorktreeDir(dataDir, key))
}

// removeTree is RemoveAll that gets through read-only directories: Go writes its
// module cache read-only, so directories are made writable first. A symlink is
// never chmodded, since that would change its target.
func removeTree(dir string) error {
	if _, err := os.Lstat(dir); os.IsNotExist(err) {
		return nil
	}
	// WalkDir never follows symlinks, so only real directories are chmodded.
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			os.Chmod(path, 0o700)
		}
		return nil
	})
	return os.RemoveAll(dir)
}

// Pod settings shared by every pod the engine starts.

const dataVolume = "data"

// DataVolume is the PVC as a pod volume.
func DataVolume(pvc string) corev1.Volume {
	return corev1.Volume{Name: dataVolume, VolumeSource: corev1.VolumeSource{
		PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: pvc},
	}}
}

// PVCMount mounts only path of the PVC (a subPath, never the whole PVC), at
// mountPath, or at path itself when mountPath is "".
func PVCMount(dataDir, path, mountPath string, readOnly bool) (corev1.VolumeMount, error) {
	rel, err := filepath.Rel(dataDir, path)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return corev1.VolumeMount{}, fmt.Errorf("%s is not under %s", path, dataDir)
	}
	if mountPath == "" {
		mountPath = path
	}
	return corev1.VolumeMount{Name: dataVolume, MountPath: mountPath, SubPath: rel, ReadOnly: readOnly}, nil
}

var immutableImageRE = regexp.MustCompile(`@sha256:[0-9a-f]{64}$|:[0-9a-f]{40}$`)

// PullPolicy is IfNotPresent only for an immutable image (a digest or a full
// commit sha tag); a moving tag like :main must be pulled every time or nodes run
// stale images.
func PullPolicy(image string) corev1.PullPolicy {
	if immutableImageRE.MatchString(image) {
		return corev1.PullIfNotPresent
	}
	return corev1.PullAlways
}

// PodSecurity is non-root with the runtime's default seccomp profile.
func PodSecurity() *corev1.PodSecurityContext {
	return &corev1.PodSecurityContext{
		RunAsNonRoot:   ptr(true),
		SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

// ContainerSecurity drops every capability and privilege escalation.
func ContainerSecurity(readOnlyRoot bool) *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr(false),
		ReadOnlyRootFilesystem:   ptr(readOnlyRoot),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
	}
}

// JobDone reports how a Job ended: JobSucceeded, JobFailed (deadline tells a
// timeout apart), or JobRunning while it has not ended.
func JobDone(job *batchv1.Job) (phase core.JobPhase, deadline bool) {
	for _, c := range job.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case batchv1.JobComplete, batchv1.JobSuccessCriteriaMet:
			return core.JobSucceeded, false
		case batchv1.JobFailed, batchv1.JobFailureTarget:
			return core.JobFailed, c.Reason == batchv1.JobReasonDeadlineExceeded
		}
	}
	switch {
	case job.Status.Succeeded > 0:
		return core.JobSucceeded, false
	case job.Status.Failed > 0:
		return core.JobFailed, false
	}
	return core.JobRunning, false
}

// Resources turns config's resource strings into requirements.
func Resources(requests, limits map[string]string) (corev1.ResourceRequirements, error) {
	var r corev1.ResourceRequirements
	var err error
	if r.Requests, err = resourceList(requests); err != nil {
		return r, err
	}
	r.Limits, err = resourceList(limits)
	return r, err
}

func resourceList(m map[string]string) (corev1.ResourceList, error) {
	if len(m) == 0 {
		return nil, nil
	}
	out := corev1.ResourceList{}
	for name, v := range m {
		q, err := resource.ParseQuantity(v)
		if err != nil {
			return nil, fmt.Errorf("resource %s: %w", name, err)
		}
		out[corev1.ResourceName(name)] = q
	}
	return out, nil
}

// EmptyDir is an emptyDir volume; medium "Memory" makes it a tmpfs, and a nil
// size leaves it unbounded.
func EmptyDir(name string, medium corev1.StorageMedium, size *resource.Quantity) corev1.Volume {
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
		EmptyDir: &corev1.EmptyDirVolumeSource{Medium: medium, SizeLimit: size},
	}}
}

// Quantity parses a size such as "16Mi".
func Quantity(s string) (*resource.Quantity, error) {
	q, err := resource.ParseQuantity(s)
	if err != nil {
		return nil, fmt.Errorf("size %q: %w", s, err)
	}
	return &q, nil
}

func ptr[T any](v T) *T { return &v }
