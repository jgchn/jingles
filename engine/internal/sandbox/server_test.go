package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/store"
)

const token = "run-token"

type fakeRuns map[string]*core.Run

func (f fakeRuns) RunByTokenHash(_ context.Context, hash string) (*core.Run, error) {
	if r := f[hash]; r != nil {
		return r, nil
	}
	return nil, store.ErrNotFound
}

type fakeSets map[string]*agentfile.Set

func (f fakeSets) Lookup(name string) (*agentfile.Set, bool) { s, ok := f[name]; return s, ok }

func hash(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func agentSet(t *testing.T, tools string) *agentfile.Set {
	t.Helper()
	set, err := agentfile.Load(map[string]string{"CLAUDE.md": "x", "cluster-prompt.md": "x", "pr-reviewer.md": `---
kind: agent
name: pr-reviewer
description: "Reviews a PR."
tools: [` + tools + `]
checkout: read
source: { connection: github, kind: pr }
triggers:
  new_code: old.version != new.version
result_line: VERDICT
ends:
  READY: {}
---
body
`})
	if err != nil || set.Agents["pr-reviewer"] == nil {
		t.Fatalf("set: %v, %v", err, set.Problems)
	}
	return set
}

// cluster scripts what Jobs do: each finishes as soon as it is created, its pod
// exits with the scripted code, and its log is the scripted text.
type cluster struct {
	mu        sync.Mutex
	condition batchv1.JobConditionType
	reason    string
	exit      map[string]int32  // by container
	logs      map[string]string // by container
	created   []string          // Job names, in order
	failWith  error             // returned from Job create
	initFails bool              // the copy init container fails
}

func newCluster() *cluster {
	return &cluster{condition: batchv1.JobComplete, exit: map[string]int32{}, logs: map[string]string{"sandbox": "ok\n", "deps": "deps log\n"}}
}

func (c *cluster) install(client *fake.Clientset) {
	client.PrependReactor("create", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		if c.failWith != nil {
			return true, nil, c.failWith
		}
		job := a.(k8stesting.CreateAction).GetObject().(*batchv1.Job)
		c.created = append(c.created, job.Name)
		job.Status.Conditions = []batchv1.JobCondition{{Type: c.condition, Status: corev1.ConditionTrue, Reason: c.reason}}
		main := job.Spec.Template.Spec.Containers[0].Name
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: job.Name + "-pod", Namespace: a.GetNamespace(), Labels: map[string]string{"job-name": job.Name}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: main,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: c.exit[main]}}}}},
		}
		if c.initFails {
			pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "copy-worktree",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}}}
		}
		if err := client.Tracker().Add(pod); err != nil {
			return true, nil, err
		}
		return false, nil, nil
	})
}

func (c *cluster) roles() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, n := range c.created {
		out = append(out, strings.Split(n, "-")[1])
	}
	return out
}

type harness struct {
	cfg     *config.Config
	run     *core.Run
	client  *fake.Clientset
	cluster *cluster
	srv     *Server
	http    *httptest.Server
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	cfg, run := setup(t)
	client := fake.NewClientset()
	cl := newCluster()
	cl.install(client)
	srv := New(client, "jchen", func() *config.Config { return cfg }, fakeRuns{hash(token): run},
		fakeSets{"agents-1": agentSet(t, "Bash, Read")})
	srv.Poll = time.Millisecond
	srv.Logs = func(_ context.Context, pod, container string) (string, error) {
		cl.mu.Lock()
		defer cl.mu.Unlock()
		return cl.logs[container], nil
	}
	h := &harness{cfg: cfg, run: run, client: client, cluster: cl, srv: srv, http: httptest.NewServer(srv.Handler())}
	t.Cleanup(h.http.Close)
	return h
}

func (h *harness) exec(t *testing.T, tok string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest("POST", h.http.URL+ExecPath, bytes.NewReader(b))
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func (h *harness) jobsLeft(t *testing.T) int {
	t.Helper()
	list, err := h.client.BatchV1().Jobs("jchen").List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return len(list.Items)
}

func TestExecRunsAJobAndReturnsItsOutput(t *testing.T) {
	h := newHarness(t)
	h.cluster.exit["sandbox"], h.cluster.logs["sandbox"] = 3, "FAIL x\n"
	status, body := h.exec(t, token, map[string]any{"argv": []string{"make", "test"}, "cwd": "pkg"})
	if status != 200 || body["exit_code"] != 3.0 || body["output"] != "FAIL x\n" || body["timed_out"] != false {
		t.Errorf("exec = %d %v", status, body)
	}
	if roles := h.cluster.roles(); !slices.Equal(roles, []string{"deps", "sandbox"}) {
		t.Errorf("jobs = %v", roles)
	}
	if h.jobsLeft(t) != 0 {
		t.Error("Jobs left behind")
	}
}

func TestDepsJobRunsOncePerRun(t *testing.T) {
	h := newHarness(t)
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			if status, body := h.exec(t, token, map[string]any{"argv": []string{"make", "test"}}); status != 200 {
				t.Errorf("exec = %d %v", status, body)
			}
		})
	}
	wg.Wait()
	if roles := h.cluster.roles(); !slices.Equal(roles, []string{"deps", "sandbox", "sandbox", "sandbox"}) {
		t.Errorf("jobs = %v", roles)
	}
}

func TestDepsNotesAndFailuresReachTheAgent(t *testing.T) {
	h := newHarness(t)
	h.cluster.logs["deps"] = "npm noise\n" + NotePrefix + "skipped npm ci in ./web (x)\n"
	h.cluster.exit["deps"] = 1
	_, body := h.exec(t, token, map[string]any{"argv": []string{"make", "test"}})
	out, _ := body["output"].(string)
	want := "[jingles: skipped npm ci in ./web (x); dependency download failed (exit 1); offline builds may fail]\n"
	if !strings.HasPrefix(out, want) || !strings.HasSuffix(out, "ok\n") || body["exit_code"] != 0.0 {
		t.Errorf("exec = %v", body)
	}
}

func TestExecTimeout(t *testing.T) {
	h := newHarness(t)
	h.cluster.condition, h.cluster.reason = batchv1.JobFailed, batchv1.JobReasonDeadlineExceeded
	_, body := h.exec(t, token, map[string]any{"argv": []string{"sleep", "1000"}})
	if body["exit_code"] != float64(TimeoutExit) || body["timed_out"] != true {
		t.Errorf("exec = %v", body)
	}
}

func TestAFailedCopyIsReported(t *testing.T) {
	h := newHarness(t)
	h.cluster.initFails = true
	h.cluster.logs["copy-worktree"] = "cp: denied\n"
	_, body := h.exec(t, token, map[string]any{"argv": []string{"ls"}})
	if body["exit_code"] != 1.0 || !strings.HasSuffix(body["output"].(string), "cp: denied\n") {
		t.Errorf("exec = %v", body)
	}
}

func TestExecTruncatesOutput(t *testing.T) {
	h := newHarness(t)
	h.cluster.logs["sandbox"] = strings.Repeat("x", MaxOutputBytes+10)
	_, body := h.exec(t, token, map[string]any{"argv": []string{"yes"}})
	if out, _ := body["output"].(string); len(out) != MaxOutputBytes {
		t.Errorf("output is %d bytes", len(out))
	}
}

func TestExecRefusals(t *testing.T) {
	h := newHarness(t)
	ls := map[string]any{"argv": []string{"ls"}}
	for _, tc := range []struct {
		name   string
		tok    string
		body   any
		status int
	}{
		{"no token", "", ls, 401},
		{"wrong token", "nope", ls, 401},
		{"cwd escape", token, map[string]any{"argv": []string{"ls"}, "cwd": "../.."}, 400},
		{"missing cwd", token, map[string]any{"argv": []string{"ls"}, "cwd": "missing"}, 400},
		{"empty argv", token, map[string]any{"argv": []string{}, "cwd": "."}, 422},
		{"no argv", token, map[string]any{}, 422},
		{"zero timeout", token, map[string]any{"argv": []string{"ls"}, "timeout_s": 0}, 422},
		{"not json", token, "x", 422},
	} {
		status, body := h.exec(t, tc.tok, tc.body)
		if status != tc.status || body["detail"] == "" {
			t.Errorf("%s: %d %v, want %d", tc.name, status, body, tc.status)
		}
	}
	// A run that has ended no longer has a sandbox.
	h.run.Status = core.RunSucceeded
	if status, _ := h.exec(t, token, ls); status != 401 {
		t.Errorf("finished run: %d", status)
	}
	if len(h.cluster.roles()) != 0 {
		t.Errorf("a refused request started %v", h.cluster.roles())
	}
}

// The token also works on api-proxy, so an agent without the sandbox tool must
// not reach the sandbox by calling the API directly.
func TestExecRefusesAnAgentWithoutTheSandbox(t *testing.T) {
	h := newHarness(t)
	h.srv.sets = fakeSets{"agents-1": agentSet(t, "Read")}
	if status, body := h.exec(t, token, map[string]any{"argv": []string{"ls"}}); status != 403 {
		t.Errorf("exec = %d %v", status, body)
	}
	h.srv.sets = fakeSets{}
	if status, _ := h.exec(t, token, map[string]any{"argv": []string{"ls"}}); status != 403 {
		t.Errorf("unknown agents ConfigMap: %d", status)
	}
}

func TestJobCreateFailureIs502(t *testing.T) {
	h := newHarness(t)
	h.cluster.failWith = apierrors.NewForbidden(schema.GroupResource{Group: "batch", Resource: "jobs"}, "x", errors.New("quota"))
	status, body := h.exec(t, token, map[string]any{"argv": []string{"ls"}})
	if status != 502 || !strings.Contains(body["detail"].(string), "sandbox Job failed: Forbidden") {
		t.Errorf("exec = %d %v", status, body)
	}
	// The deps Job could not start either. Deps run once per run, so the run's
	// later sandboxes carry the note.
	h.cluster.failWith = nil
	_, body = h.exec(t, token, map[string]any{"argv": []string{"ls"}})
	if out := body["output"].(string); !strings.HasPrefix(out, "[jingles: dependency download could not start (Forbidden)]") {
		t.Errorf("output = %q", out)
	}
}
