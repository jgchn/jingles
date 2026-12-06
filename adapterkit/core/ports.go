package core

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"
)

// Token picks which of Jingles' GitHub tokens a request uses. The caller chooses:
// the GitHub client never decides on its own to use the write token.
type Token string

const (
	TokenWrite  Token = "write"  // jingles-github
	TokenRead   Token = "read"   // jingles-github-read
	TokenPublic Token = "public" // public repos beyond the watched ones; anonymous if unset
)

// RESTRequest is one GitHub REST call. Path is relative to the API root and may
// carry a query string ("/repos/o/r/pulls?state=open").
type RESTRequest struct {
	Token  Token
	Method string
	Path   string
	Body   []byte      // JSON, or nil
	Header http.Header // extra headers, for example If-None-Match
}

// GraphQLRequest is one GitHub GraphQL call.
type GraphQLRequest struct {
	Token     Token
	Query     string
	Variables map[string]any
}

// Response is GitHub's answer as received. For GraphQL, Body is the whole
// {"data": ..., "errors": ...} document.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// GitHub is the transport every GitHub caller goes through. A non-2xx status is
// a Response, not an error; an error means no usable answer arrived.
type GitHub interface {
	REST(ctx context.Context, req RESTRequest) (*Response, error)
	GraphQL(ctx context.Context, req GraphQLRequest) (*Response, error)
}

// Checkout says whether an agent's pod gets the subject's code.
type Checkout string

const (
	CheckoutNone  Checkout = "none"
	CheckoutRead  Checkout = "read"
	CheckoutWrite Checkout = "write"
)

// Identity is who a run's commits are authored as.
type Identity struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// Runtime is how an agent runs in its pod.
type Runtime string

const (
	RuntimeClaude Runtime = "claude"
	RuntimeScript Runtime = "script"
)

// LaunchSpec is everything the Job launcher needs to start a run's pod. The engine
// resolves it from the agent file and config; the launcher adds no policy.
type LaunchSpec struct {
	Run      Run
	Runtime  Runtime
	Image    string   // resolved from config images:, never from an agent file
	Model    string   // already alias-translated; "" for scripts that call no model
	Script   string   // runtime script: the code file's name in the agents ConfigMap
	Checkout Checkout // none, read, or write
	Sandbox  bool
	// Token is the per-run token, handed to the pod through a Secret; it is not
	// stored anywhere else.
	Token string
	// Env and Mounts are what the subject's Workspace adds; the contract's env
	// wins over Env.
	Env     map[string]string
	Mounts  []Mount
	Timeout time.Duration
	// Tools are the adapters' tools the run gets, by connection.
	Tools []ToolMount
	// SecretEnv are variable names the pod strips from the agent's env.
	SecretEnv []string
}

// Mount is a directory of the controller's volume a run's pod sees. A writable
// one is created before the launch.
type Mount struct {
	Source   string // a path on the controller's volume
	Path     string // where the pod sees it; "" means Source
	ReadOnly bool
}

// JobPhase is what the launcher can tell about a run's pod.
type JobPhase string

const (
	JobPending   JobPhase = "pending"
	JobRunning   JobPhase = "running"
	JobSucceeded JobPhase = "succeeded"
	JobFailed    JobPhase = "failed"
	JobMissing   JobPhase = "missing" // no Job for the run, for example after a TTL cleanup
)

// Launcher starts and stops run pods.
type Launcher interface {
	Launch(ctx context.Context, spec LaunchSpec) error
	Phase(ctx context.Context, runID int64) (JobPhase, error)
	Cancel(ctx context.Context, runID int64) error
}

// Alert is one message for the owner: a ping (ready, blocked, rejected, needs_look)
// or an engine problem (config, github, crashes).
type Alert struct {
	Kind    string
	Subject *SubjectKey // nil for alerts about the engine itself
	Text    string
	URL     string // where to look, if anywhere
}

// AlertSink delivers alerts. Quiet hours and once-per-head rules are the engine's,
// not the sink's.
type AlertSink interface {
	Send(ctx context.Context, a Alert) error
}

// Clock lets tests control time.
type Clock interface {
	Now() time.Time
}

// SystemClock is the real clock.
type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

// FakeClock is a settable clock for tests in any package.
type FakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func NewFakeClock(t time.Time) *FakeClock { return &FakeClock{now: t} }

func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// DecodeJSON decodes GitHub JSON for CEL: objects become map[string]any, arrays
// []any, and whole numbers int64, so ids compare as ints rather than floats.
func DecodeJSON(b []byte) (any, error) {
	var v any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	return normalizeNumbers(v), nil
}

func normalizeNumbers(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = normalizeNumbers(e)
		}
	case []any:
		for i, e := range x {
			x[i] = normalizeNumbers(e)
		}
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
		f, _ := x.Float64()
		return f
	}
	return v
}
