package core

import "time"

// The wire contract between a run's pod and the controller pod. The in-pod helpers
// (jingles-gh, jingles-gh-get, jingles-push, sandbox-run) and the servers (api-proxy,
// the sandbox API) both build on these names, so they never drift apart.

// Ports and paths of api-proxy, served by jingles-controller on cluster.api_proxy_port.
const (
	// Any path but ProxyStatePath is /<connection>/<rest>, handed to that
	// connection's adapter: for a GitHub connection, METHOD
	// /<connection>/repos/o/r/... as api.github.com would take it,
	// /<connection>/graphql for one GraphQL request body, and
	// /<connection>/push (PushPath) for the push of the run's bundle.

	// PushPath, under the run's own connection, asks its adapter to push the
	// run's bundle (PushRequest).
	PushPath = "/push"
	// ProxyStatePath reads (GET) and writes (PUT) a script agent's state (StateRecord):
	// GET ?head=<sha> for the run's subject at a head, or ?key=<name> for a record
	// of the agent's own that spans subjects.
	ProxyStatePath = "/state"
)

// RunTokenHeader carries the per-run token on every call to api-proxy and the
// sandbox API, as "Authorization: Bearer <token>".
const RunTokenHeader = "Authorization"

// Refusal is api-proxy's answer, with status 403, when a call is not allowed, and
// with 409 when it is allowed but cannot be done now (for example the head moved).
// A forwarded call returns GitHub's own status and body unchanged.
type Refusal struct {
	Refused string `json:"refused"` // one line, safe to show the agent
	Action  string `json:"action,omitempty"`
}

// PushRequest asks for pr.push (fast-forward of the PR head) or, with Create, the
// create-ref variant. The bundle is BundleFile in the run dir; the controller reads it
// from the PVC and never trusts the pod's claim about its contents.
type PushRequest struct {
	Commit string `json:"commit"`           // the full sha the bundle ends at
	Branch string `json:"branch,omitempty"` // create-ref only: the new branch name
	Create bool   `json:"create,omitempty"`
}

// PushResult is the answer to a PushRequest that was carried out.
type PushResult struct {
	Pushed string `json:"pushed"` // the commit now at the branch tip
	Branch string `json:"branch"`
}

// StateRecord is one script-agent record, always the run token's agent's: a
// decision keyed by subject and head, or, with Key, a record keyed by that name
// alone, for what spans subjects (a cache, what happened before for an author).
type StateRecord struct {
	Subject SubjectKey     `json:"subject"`
	Head    string         `json:"head,omitempty"`
	Key     string         `json:"key,omitempty"`
	Value   map[string]any `json:"value"`
	At      time.Time      `json:"at"`
}

// Files in a run's directory (cluster.data_dir/runs/<id>/), shared by the agent pod
// and the controller through the PVC.
const (
	RunContextFile = "run-context.json" // written by the controller before launch
	TranscriptFile = "transcript.jsonl"
	ResultFile     = "result.json" // written by jingles-agent-run, always, even on failure
	BundleFile     = "push.bundle" // written by jingles-push before it calls PushPath
)

// Environment variables a run's pod gets.
const (
	EnvRunContext = "JINGLES_RUN_CONTEXT" // path of RunContextFile
	EnvRunDir     = "JINGLES_RUN_DIR"
	EnvWorktree   = "JINGLES_WORKTREE"
	EnvProxyURL   = "JINGLES_PROXY_URL" // base URL of api-proxy
	// EnvConnection is the run's subject's connection, where jingles-gh and
	// jingles-gh-get send calls that name no other.
	EnvConnection = "JINGLES_CONNECTION"
	EnvSandboxURL = "JINGLES_SANDBOX_URL" // base URL of the sandbox API
	EnvTokenFile  = "JINGLES_RUN_TOKEN_FILE"
	EnvAgentsDir  = "JINGLES_AGENTS_DIR" // the pinned agents ConfigMap
	EnvModel      = "JINGLES_MODEL"      // already alias-translated
	// EnvCheckoutSource is a read-only git repository the worktree is cloned
	// from, and EnvCheckoutRef the ref in it the worktree checks out. The
	// subject's connection sets both when the run checks out code.
	EnvCheckoutSource = "JINGLES_MIRROR"
	EnvCheckoutRef    = "JINGLES_CHECKOUT_REF"
	// Set by jingles-agent-run for the agent's children (the tools).
	EnvCheckout  = "JINGLES_CHECKOUT"   // none, read, or write
	EnvStartHead = "JINGLES_START_HEAD" // the commit the worktree was checked out at
)

// The LLM sidecar's environment. EnvLiteLLMKey is in no other container's.
const (
	EnvLiteLLMKey  = "LITELLM_KEY"
	EnvLLMUpstream = "JINGLES_LLM_UPSTREAM" // llm.base_url
)

// RunContext is what the controller tells a run before it starts. It replaces
// review-context.json and the per-agent output files.
type RunContext struct {
	RunID   int64       `json:"run_id"`
	Agent   string      `json:"agent"`
	Subject SubjectKey  `json:"subject"`
	Kind    SubjectKind `json:"kind"`
	Trigger string      `json:"trigger"`
	// Version is the subject's version the run works on (a PR's head commit).
	Version string `json:"version,omitempty"`
	// URL is where a person looks at the subject, "" when it has no page.
	URL string `json:"url,omitempty"`
	// LastVersion is the subject's version at this agent's last successful run.
	LastVersion string `json:"last_version,omitempty"`
	// Grant is the run's grant rendered for the prompt: what it may read and do.
	Grant string `json:"grant"`
	// Vars are the subject's source's values for the prompt, as $JINGLES_<NAME>
	// by lowercase name (GitHub's posting, manual or auto).
	Vars map[string]string `json:"vars,omitempty"`
	// Config is config.yaml's settings as CEL's config sees them (no grants,
	// actions, or scopes), with every default filled in and durations in seconds,
	// so a script reads its settings here rather than parsing config.yaml.
	Config map[string]any `json:"config,omitempty"`
	// Snapshot is the subject as the agent's triggers saw it when the run started
	// (its CI with the agent's ignore_checks left out).
	Snapshot map[string]any `json:"snapshot,omitempty"`
	// Earlier lists the audit entries of an earlier run on this head that a crash cut
	// short, so a rerun knows what is already done.
	Earlier []AuditEntry `json:"earlier,omitempty"`
	// Feedback is what my edits to this agent's recent pending reviews said about
	// its findings (DESIGN 6.3), newest first.
	Feedback []Feedback `json:"feedback,omitempty"`
}

// Feedback is one signal from my edit to an agent's pending review: a finding I
// deleted (bad) or rewrote (edited) before submitting.
type Feedback struct {
	Subject SubjectKey `json:"subject"`
	Path    string     `json:"path,omitempty"`
	Line    int        `json:"line,omitempty"`
	Finding string     `json:"finding"`
	Signal  string     `json:"signal"`
	At      time.Time  `json:"at"`
}

// RunResult is ResultFile: how the run ended, as jingles-agent-run saw it.
type RunResult struct {
	ResultLine string  `json:"result_line,omitempty"` // for example "VERDICT: CONTINUE"
	EndState   string  `json:"end_state,omitempty"`   // "CONTINUE"
	Detail     string  `json:"detail,omitempty"`
	CostUSD    float64 `json:"cost_usd,omitempty"`
	Error      string  `json:"error,omitempty"`
}
