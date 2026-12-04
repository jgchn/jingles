// Package sandbox is the sandbox API: agent pods run tests through it, in sandbox
// Jobs with no network, no Secrets, and no service account token, on a copy of
// the worktree. It is served on cluster.sandbox_api_port, which only agent pods
// reach (NetworkPolicy).
//
// POST /v1/exec takes a Request and answers a Response, as sandbox-run expects:
// 401 unless the bearer token belongs to a running run, 403 if the run's agent
// has no sandbox, 400 if cwd escapes the worktree, 422 for a malformed body, and
// 502 if the Job could not be created. Errors are {"detail": "..."}. At most
// limits.sandbox_jobs sandbox and deps Jobs run at once; extra requests wait.
//
// Before a run's first sandbox, a deps Job downloads the PR's Go modules and npm
// packages into the run's own cache, so sandboxes build offline.
package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/jgchn/jingles/engine/internal/agentfile"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/k8s"
	"github.com/jgchn/jingles/engine/internal/store"
)

const (
	ExecPath       = "/v1/exec"
	MaxOutputBytes = 1 << 20
	// maxOutputLines: the log is read from this many lines from the end, then capped.
	maxOutputLines = 20000
	TimeoutExit    = 124
	// waitGrace is beyond activeDeadlineSeconds, for scheduling and log collection.
	waitGrace    = 120 * time.Second
	maxBodyBytes = 1 << 20
)

// Runs finds the run a token belongs to; *store.Store is one.
type Runs interface {
	RunByTokenHash(ctx context.Context, hash string) (*core.Run, error)
}

// Sets finds a pinned agent set; *k8s.AgentSets is one.
type Sets interface {
	Lookup(configMap string) (*agentfile.Set, bool)
}

// Server is the sandbox API.
type Server struct {
	client    kubernetes.Interface
	namespace string
	config    func() *config.Config
	runs      Runs
	sets      Sets
	slots     chan struct{}

	// Logs reads a container's log tail; tests replace it (the fake clientset
	// always answers "fake logs").
	Logs func(ctx context.Context, pod, container string) (string, error)
	// Poll is how often a Job is checked while it runs.
	Poll time.Duration

	mu   sync.Mutex
	deps map[int64]*depsRun // run id to its one deps Job
}

type depsRun struct {
	mu   sync.Mutex
	done bool
	note string
}

// New makes the server. The slot count is limits.sandbox_jobs at start.
func New(client kubernetes.Interface, namespace string, cfg func() *config.Config, runs Runs, sets Sets) *Server {
	s := &Server{client: client, namespace: namespace, config: cfg, runs: runs, sets: sets,
		slots: make(chan struct{}, cfg().Limits.SandboxJobs), Poll: time.Second, deps: map[int64]*depsRun{}}
	s.Logs = s.podLogs
	return s
}

// Handler serves the API.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+ExecPath, s.exec)
	return mux
}

type httpError struct {
	status int
	detail string
}

func (e *httpError) Error() string { return e.detail }

func fail(status int, format string, args ...any) error {
	return &httpError{status: status, detail: fmt.Sprintf(format, args...)}
}

func (s *Server) exec(w http.ResponseWriter, r *http.Request) {
	resp, err := s.handle(r)
	if err != nil {
		var he *httpError
		if !errors.As(err, &he) {
			slog.Error("sandbox API", "err", err)
			he = &httpError{status: http.StatusInternalServerError, detail: "internal error"}
		}
		writeJSON(w, he.status, map[string]string{"detail": he.detail})
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handle(r *http.Request) (*Response, error) {
	ctx := r.Context()
	run, err := s.authorize(ctx, r.Header.Get(core.RunTokenHeader))
	if err != nil {
		return nil, err
	}
	req, err := decode(r)
	if err != nil {
		return nil, err
	}
	if !s.hasSandbox(run) {
		return nil, fail(http.StatusForbidden, "agent %s has no sandbox", run.Agent)
	}
	cfg := s.config()
	if _, err := ResolveCwd(k8s.WorktreeDir(cfg.Cluster.DataDir, run.Subject), req.Cwd); err != nil {
		return nil, fail(http.StatusBadRequest, "%v", err)
	}
	note := s.ensureDeps(ctx, cfg, run)
	job, err := BuildSandboxJob(cfg, run, req, jobName(k8s.RoleSandbox, run.ID))
	if err != nil {
		return nil, err
	}
	release, err := s.acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer release()
	res, err := s.runJob(ctx, job, "sandbox")
	if err != nil {
		if apiErr := apierrors.APIStatus(nil); errors.As(err, &apiErr) {
			return nil, fail(http.StatusBadGateway, "sandbox Job failed: %s", apiErr.Status().Reason)
		}
		return nil, err
	}
	resp := &Response{Output: res.output}
	switch {
	case res.deadline:
		resp.ExitCode, resp.TimedOut = TimeoutExit, true
	case res.code != nil:
		resp.ExitCode = *res.code
	case res.phase != core.JobSucceeded:
		resp.ExitCode = 1
	}
	if note != "" {
		resp.Output = "[jingles: " + note + "]\n" + resp.Output
	}
	return resp, nil
}

func (s *Server) authorize(ctx context.Context, header string) (*core.Run, error) {
	scheme, token, _ := strings.Cut(header, " ")
	if !strings.EqualFold(scheme, "bearer") || token == "" {
		return nil, fail(http.StatusUnauthorized, "missing bearer token")
	}
	sum := sha256.Sum256([]byte(token))
	run, err := s.runs.RunByTokenHash(ctx, hex.EncodeToString(sum[:]))
	if errors.Is(err, store.ErrNotFound) || err == nil && run.Status != core.RunRunning {
		return nil, fail(http.StatusUnauthorized, "token does not match a running run")
	}
	return run, err
}

// hasSandbox: the pod only learns the sandbox URL when its agent has the sandbox,
// but the token is the same one api-proxy takes, so the API checks too.
func (s *Server) hasSandbox(run *core.Run) bool {
	set, ok := s.sets.Lookup(run.AgentsConfigMap)
	if !ok {
		return false
	}
	a := set.Agents[run.Agent]
	return a != nil && a.UsesSandbox()
}

func decode(r *http.Request) (Request, error) {
	var req Request
	body := http.MaxBytesReader(nil, r.Body, maxBodyBytes)
	if err := json.NewDecoder(body).Decode(&req); err != nil {
		return req, fail(http.StatusUnprocessableEntity, "invalid body: %v", err)
	}
	if len(req.Argv) == 0 {
		return req, fail(http.StatusUnprocessableEntity, "argv must have at least one item")
	}
	if req.TimeoutS != nil && *req.TimeoutS < 1 {
		return req, fail(http.StatusUnprocessableEntity, "timeout_s must be at least 1")
	}
	if req.Cwd == "" {
		req.Cwd = "."
	}
	return req, nil
}

func (s *Server) acquire(ctx context.Context) (func(), error) {
	select {
	case s.slots <- struct{}{}:
		return func() { <-s.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ensureDeps runs the run's deps Job once; a run's concurrent sandboxes wait for
// it. It returns a note for the agent, or "".
func (s *Server) ensureDeps(ctx context.Context, cfg *config.Config, run *core.Run) string {
	s.mu.Lock()
	d := s.deps[run.ID]
	if d == nil {
		d = &depsRun{}
		s.deps[run.ID] = d
	}
	s.mu.Unlock()
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.done {
		// Not tied to this request: other sandboxes of the run wait on the result.
		d.note, d.done = s.runDeps(context.WithoutCancel(ctx), cfg, run), true
	}
	return d.note
}

// runDeps runs the deps Job; "" on success, else a one-line note for the agent.
func (s *Server) runDeps(ctx context.Context, cfg *config.Config, run *core.Run) string {
	job, err := BuildDepsJob(cfg, run, jobName(k8s.RoleDeps, run.ID))
	if err == nil {
		err = os.MkdirAll(k8s.GoModCache(cfg.Cluster.DataDir, run.ID), 0o755)
	}
	if err != nil {
		slog.Error("deps Job", "run", run.ID, "err", err)
		return fmt.Sprintf("dependency download could not start (%v)", err)
	}
	release, _ := s.acquire(ctx) // ctx never ends
	res, err := s.runJob(ctx, job, "deps")
	release()
	if err != nil {
		slog.Error("deps Job", "run", run.ID, "err", err)
		reason := err.Error()
		if apiErr := apierrors.APIStatus(nil); errors.As(err, &apiErr) {
			reason = string(apiErr.Status().Reason)
		}
		return fmt.Sprintf("dependency download could not start (%s)", reason)
	}
	var notes []string
	for line := range strings.SplitSeq(res.output, "\n") {
		if note, ok := strings.CutPrefix(line, NotePrefix); ok {
			notes = append(notes, note)
		}
	}
	if res.phase != core.JobSucceeded || res.code != nil && *res.code != 0 {
		slog.Warn("deps Job failed", "run", run.ID, "phase", res.phase, "tail", tail(res.output, 2000))
		why := "failed"
		switch {
		case res.code != nil && *res.code != 0:
			why = fmt.Sprintf("failed (exit %d)", *res.code)
		case res.deadline:
			why = "timed out"
		}
		notes = append(notes, "dependency download "+why+"; offline builds may fail")
	}
	return strings.Join(notes, "; ")
}

type jobResult struct {
	phase    core.JobPhase
	deadline bool
	code     *int // the container's exit code, if it got one
	output   string
}

// runJob creates the Job, waits for it, reads its pod's result, and deletes it.
func (s *Server) runJob(ctx context.Context, job *batchv1.Job, container string) (jobResult, error) {
	jobs := s.client.BatchV1().Jobs(s.namespace)
	if _, err := jobs.Create(ctx, job, metav1.CreateOptions{}); err != nil {
		return jobResult{}, err
	}
	defer func() {
		if err := k8s.DeleteJob(context.WithoutCancel(ctx), s.client, s.namespace, job.Name); err != nil {
			slog.Warn("deleting Job", "job", job.Name, "err", err)
		}
	}()
	limit := time.Duration(*job.Spec.ActiveDeadlineSeconds)*time.Second + waitGrace
	res, err := s.wait(ctx, job.Name, limit)
	if err != nil {
		return res, err
	}
	res.code, res.output = s.podResult(ctx, job.Name, container)
	return res, nil
}

func (s *Server) wait(ctx context.Context, name string, limit time.Duration) (jobResult, error) {
	end := time.Now().Add(limit)
	for {
		job, err := s.client.BatchV1().Jobs(s.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return jobResult{}, err
		}
		if phase, deadline := k8s.JobDone(job); phase != core.JobRunning {
			return jobResult{phase: phase, deadline: deadline}, nil
		}
		if time.Now().After(end) {
			return jobResult{phase: core.JobFailed, deadline: true}, nil
		}
		select {
		case <-ctx.Done():
			return jobResult{}, ctx.Err()
		case <-time.After(s.Poll):
		}
	}
}

// podResult is the container's exit code and the tail of its log, or those of
// the first failed init container: a failed worktree copy means the main
// container never ran.
func (s *Server) podResult(ctx context.Context, job, container string) (*int, string) {
	pods, err := s.client.CoreV1().Pods(s.namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job})
	if err != nil || len(pods.Items) == 0 {
		return nil, ""
	}
	pod := pods.Items[len(pods.Items)-1]
	var code *int
	for _, st := range pod.Status.ContainerStatuses {
		if t := st.State.Terminated; t != nil {
			code = ptr(int(t.ExitCode))
		}
	}
	for _, st := range pod.Status.InitContainerStatuses {
		if t := st.State.Terminated; t != nil && t.ExitCode != 0 {
			code, container = ptr(int(t.ExitCode)), st.Name
			break
		}
	}
	out, err := s.Logs(ctx, pod.Name, container)
	if err != nil {
		out = fmt.Sprintf("[sandbox log unavailable: %v]", err)
	}
	return code, tail(out, MaxOutputBytes)
}

// podLogs is bounded server-side, so a chatty test cannot exhaust the
// controller's memory.
func (s *Server) podLogs(ctx context.Context, pod, container string) (string, error) {
	b, err := s.client.CoreV1().Pods(s.namespace).GetLogs(pod, &corev1.PodLogOptions{
		Container: container, TailLines: ptr(int64(maxOutputLines)), LimitBytes: ptr(int64(MaxOutputBytes)),
	}).DoRaw(ctx)
	return string(b), err
}

// tail is the last n bytes of s, as valid UTF-8.
func tail(s string, n int) string {
	if len(s) > n {
		s = s[len(s)-n:]
	}
	return strings.ToValidUTF8(s, "�")
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	var buf bytes.Buffer
	json.NewEncoder(&buf).Encode(v)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(buf.Bytes())
}
