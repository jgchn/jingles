package verify

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/k8s"
)

// The config needs a connection; verify cares about none of it.
func init() { adapter.Register(adapter.Info{Name: "test"}) }

func testConfig(t *testing.T) *config.Config {
	t.Helper()
	cfg, err := config.Parse([]byte(`
owner: jgchn
connections: { test: { adapter: test } }
llm: { base_url: http://litellm }
images: { agent: agent-img, sandbox: sandbox-img }
`))
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

var run = &core.Run{ID: 7, Agent: "pr-fixer", Subject: core.SubjectKey{Origin: "test", Kind: "thing", ID: "3"}}

// request is a verify call reading the source dir under the data dir.
func request(cfg *config.Config, image, script string, env map[string]string) adapter.VerifyRequest {
	return adapter.VerifyRequest{Run: run, Source: filepath.Join(cfg.Cluster.DataDir, "sources", "3"), Image: image, Script: script, Env: env}
}

func TestBuildJobIsLockedDown(t *testing.T) {
	cfg := testConfig(t)
	job, err := BuildJob(cfg, request(cfg, "", `git -C /mirror merge-base --is-ancestor "$BASE" "$NEW"`,
		map[string]string{"NEW": "b", "BASE": "a"}), "jingles-verify-7-1")
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	ct := pod.Containers[0]
	if job.Labels[k8s.LabelRole] != string(k8s.RoleSandbox) || ct.Image != "sandbox-img" {
		t.Errorf("role %s, image %s", job.Labels[k8s.LabelRole], ct.Image)
	}
	if *pod.AutomountServiceAccountToken || len(pod.InitContainers) != 0 {
		t.Error("a verify pod gets no service account token and no sidecar")
	}
	m := ct.VolumeMounts[0]
	if m.MountPath != MirrorPath || !m.ReadOnly || m.SubPath != "sources/3" {
		t.Errorf("mirror mount %+v", m)
	}
	for _, e := range ct.Env {
		if e.ValueFrom != nil {
			t.Errorf("env %s comes from a Secret", e.Name)
		}
	}
	if ct.Env[0].Name != "BASE" || ct.Env[1].Name != "NEW" {
		t.Errorf("env %v", ct.Env)
	}
	if _, err := BuildJob(cfg, request(cfg, "missing", "true", nil), "x"); err == nil {
		t.Error("an unknown image key was accepted")
	}
	outside := request(cfg, "", "true", nil)
	outside.Source = "/etc"
	if _, err := BuildJob(cfg, outside, "x"); err == nil {
		t.Error("a source outside the data dir was mounted")
	}
}

// finish marks the first Job that shows up as ended with cond.
func finish(t *testing.T, client *fake.Clientset, cond batchv1.JobConditionType, reason string) {
	go func() {
		for range 200 {
			list, _ := client.BatchV1().Jobs("ns").List(context.Background(), metav1.ListOptions{})
			if len(list.Items) == 1 {
				j := list.Items[0]
				j.Status.Conditions = []batchv1.JobCondition{{Type: cond, Status: corev1.ConditionTrue, Reason: reason}}
				client.BatchV1().Jobs("ns").UpdateStatus(context.Background(), &j, metav1.UpdateOptions{})
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	}()
}

func TestVerifyAnswersByExitCode(t *testing.T) {
	cfg := testConfig(t)
	for name, tc := range map[string]struct {
		cond    batchv1.JobConditionType
		reason  string
		want    bool
		wantErr bool
	}{
		"exit 0":   {batchv1.JobComplete, "", true, false},
		"exit 1":   {batchv1.JobFailed, "BackoffLimitExceeded", false, false},
		"deadline": {batchv1.JobFailed, batchv1.JobReasonDeadlineExceeded, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewClientset()
			v := &Verifier{Client: client, Namespace: "ns", Config: func() *config.Config { return cfg }, Poll: 5 * time.Millisecond}
			finish(t, client, tc.cond, tc.reason)
			ok, err := v.Verify(context.Background(), request(cfg, "", "true", nil))
			if ok != tc.want || (err != nil) != tc.wantErr {
				t.Errorf("Verify = %v, %v", ok, err)
			}
			// The Job is deleted once answered.
			if list, _ := client.BatchV1().Jobs("ns").List(context.Background(), metav1.ListOptions{}); len(list.Items) != 0 {
				t.Errorf("%d Jobs left", len(list.Items))
			}
		})
	}
}
