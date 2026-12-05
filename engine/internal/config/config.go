// Package config is config.yaml: the engine's settings, the agents' grants, the
// action vocabulary, and scopes. Secrets never live in it; they come from the
// environment variables populated from the jingles-* Secrets.
//
// YAML library: yaml.v3 at go.yaml.in/yaml/v3, its maintained home (the same
// code as the archived gopkg.in/yaml.v3, and already a dependency of cel-go),
// not sigs.k8s.io/yaml. Scopes depend on key order (a fetch or let may use the
// ones before it), and yaml.v3's nodes keep that order and carry line numbers for
// errors; sigs.k8s.io/yaml goes through JSON objects, which are unordered.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	_ "time/tzdata" // the image is static and may have no zoneinfo

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/engine/internal/policy"
)

// Paths and environment variables.
const (
	EnvConfig         = "JINGLES_CONFIG" // path to config.yaml
	DefaultConfigPath = "/etc/jingles/config.yaml"
	EnvGitHubToken    = "GITHUB_TOKEN"      // jingles-github; api-proxy only
	EnvGitHubRead     = "GITHUB_READ_TOKEN" // jingles-github-read; api-proxy only
	EnvGitHubPublic   = "GITHUB_PUBLIC_TOKEN"
	EnvLiteLLMKey     = "LITELLM_KEY"
	slackWebhookURL   = "https://hooks.slack.com/"
)

// Config is config.yaml after defaults and validation.
type Config struct {
	Owner     string   `yaml:"owner"`
	Namespace string   `yaml:"namespace"`
	Timezone  string   `yaml:"timezone"`
	Repos     []string `yaml:"repos"`
	// Paused stops new runs from starting, as the engine's paused kv flag does;
	// queued runs wait. A config change, since the control issue is gone.
	Paused     bool       `yaml:"paused"`
	Models     Models     `yaml:"models"`
	LLM        LLM        `yaml:"llm"`
	Posting    Posting    `yaml:"posting"`
	Review     Review     `yaml:"review"`
	Fixer      Fixer      `yaml:"fixer"`
	Assigner   Assigner   `yaml:"assigner"`
	CIApprover CIApprover `yaml:"ci_approver"`
	Issues     Issues     `yaml:"issues"`
	Limits     Limits     `yaml:"limits"`
	Alerts     Alerts     `yaml:"alerts"`
	Retention  Retention  `yaml:"retention"`
	Cluster    Cluster    `yaml:"cluster"`
	// Images maps the keys agent files and scopes name to image references, so no
	// image reference ever comes from an agent file.
	Images  map[string]string  `yaml:"images"`
	Agents  map[string]*Grant  `yaml:"agents"`
	Actions map[string]*Action `yaml:"actions"`
	Scopes  map[string]*Scope  `yaml:"scopes"`

	loc    *time.Location
	quiet  *timeRange
	values map[string]any
}

type Models struct {
	Defaults ModelDefaults `yaml:"defaults"`
	// Default is the model for agents not listed in Agents and whose file says
	// model: inherit.
	Default string            `yaml:"default"`
	Agents  map[string]string `yaml:"agents"`
}

type ModelDefaults struct {
	Disable1MContext bool   `yaml:"disable_1m_context"`
	AutoCompact      string `yaml:"auto_compact"`
}

type LLM struct {
	BaseURL        string            `yaml:"base_url"` // LiteLLM proxy root
	LiteLLMAliases map[string]string `yaml:"litellm_aliases"`
}

// Mode is a posting mode: in manual, every action but pr.review is refused and
// reviews stay my pending review.
type Mode string

const (
	ModeManual Mode = "manual"
	ModeAuto   Mode = "auto"
)

// Posting picks the mode per subject by its author, as today.
type Posting struct {
	MyPRs     Mode `yaml:"my_prs"`
	OthersPRs Mode `yaml:"others_prs"`
}

type Review struct {
	IncludeTeamRequests bool `yaml:"include_team_requests"`
	// StaleAfter: a subject with no human activity this long goes dormant.
	StaleAfter Duration `yaml:"stale_after"`
	// IgnoreChecks hold back neither a review nor an approval (an optional
	// coverage bot, say).
	IgnoreChecks []string `yaml:"ignore_checks"`
	// Approve lets a READY review of someone else's PR approve it (scope when-green).
	Approve bool `yaml:"approve"`
}

type Fixer struct {
	// The fixer's commit author; empty means the owner and its noreply email.
	CommitName             string `yaml:"commit_name"`
	CommitEmail            string `yaml:"commit_email"`
	HandleCIFailures       bool   `yaml:"handle_ci_failures"`
	HandleMergeConflicts   bool   `yaml:"handle_merge_conflicts"`
	RerunFlakyOnce         bool   `yaml:"rerun_flaky_once"`
	RespondToHumanComments bool   `yaml:"respond_to_human_comments"`
}

type Assigner struct {
	MaxDiffChars   int      `yaml:"max_diff_chars"`
	SensitivePaths []string `yaml:"sensitive_paths"`
}

type CIApprover struct {
	Mode            string   `yaml:"mode"`  // suggest | auto
	Scope           string   `yaml:"scope"` // reviewed | all
	MaxDiffChars    int      `yaml:"max_diff_chars"`
	MinAccountAge   Duration `yaml:"min_account_age"`
	CIPaths         []string `yaml:"ci_paths"`
	DependencyPaths []string `yaml:"dependency_paths"`
	InertPaths      []string `yaml:"inert_paths"`
}

type Issues struct {
	Backfill   bool     `yaml:"backfill"`
	AskTimeout Duration `yaml:"ask_timeout"`
	// HandOff marks the implementer's draft ready for review after a READY
	// self-review, requesting up to Reviewers people (pr-handoff).
	HandOff   bool                 `yaml:"hand_off"`
	Reviewers int                  `yaml:"reviewers"`
	Repos     map[string]IssueRepo `yaml:"repos"`
}

type IssueRepo struct {
	SkipLabels []string `yaml:"skip_labels"`
}

type Limits struct {
	AgentJobs    int      `yaml:"agent_jobs"` // the global cap on active runs
	SandboxJobs  int      `yaml:"sandbox_jobs"`
	AgentTimeout Duration `yaml:"agent_timeout"`
	TestTimeout  Duration `yaml:"test_timeout"`
	// CallsPerRun caps successful calls of one action per run when its grant entry
	// has no max.
	CallsPerRun int `yaml:"calls_per_run"`
}

// Alert sinks.
const (
	SinkNone   = "none"
	SinkSlack  = "slack"
	SinkGitHub = "github"
)

// Alerts is the minimal built-in sink for alerts and pings.
type Alerts struct {
	Sink string `yaml:"sink"` // none | slack | github
	// SlackWebhookEnv names the env var (from a Secret) holding the Slack workflow
	// webhook URL; the URL itself never appears in config.
	SlackWebhookEnv string `yaml:"slack_webhook_env"`
	// GitHubIssue is "owner/repo#number", commented on with the jgchn token.
	GitHubIssue string `yaml:"github_issue"`
	QuietHours  string `yaml:"quiet_hours"` // "HH:MM-HH:MM" local time, may wrap; "" disables
}

// Retention is how long the engine's daily retention pass keeps what grows
// without bound; 0 keeps it forever. A closed subject's snapshot goes once it
// closed longer than the longest closed_within of the agents, and runs rows stay.
type Retention struct {
	RunDirs Duration `yaml:"run_dirs"` // runs/<id>/, transcripts included, after the run ended
	Audit   Duration `yaml:"audit"`    // audit entries; unsettled ones always stay
	// ClosedState is pings and agents' state on a subject, after it closed.
	ClosedState Duration `yaml:"closed_state"`
}

type Resources struct {
	Requests map[string]string `yaml:"requests"`
	Limits   map[string]string `yaml:"limits"`
}

// Cluster is deployment wiring shared by the controller, its Jobs, and deploy/.
type Cluster struct {
	PVC                   string    `yaml:"pvc"`
	DataDir               string    `yaml:"data_dir"`
	AgentServiceAccount   string    `yaml:"agent_service_account"`
	ControllerInternalURL string    `yaml:"controller_internal_url"`
	HealthPort            int       `yaml:"health_port"`
	SandboxAPIPort        int       `yaml:"sandbox_api_port"`
	APIProxyPort          int       `yaml:"api_proxy_port"`
	JobTTL                Duration  `yaml:"job_ttl"`
	ConfigMap             string    `yaml:"config_map"`   // jingles-config, mounted at /etc/jingles
	AgentsLabel           string    `yaml:"agents_label"` // marks the agents ConfigMaps
	AgentsKept            int       `yaml:"agents_kept"`  // newest agents ConfigMaps kept besides pinned ones
	AgentResources        Resources `yaml:"agent_resources"`
	SandboxResources      Resources `yaml:"sandbox_resources"`
	SandboxWorktreeSize   string    `yaml:"sandbox_worktree_size"`
	// RunCacheSize caps a run's dependency cache on the PVC: a deps Job that
	// fills more empties it and stops, and the run's tests go without.
	RunCacheSize string `yaml:"run_cache_size"`
}

func defaults() Config {
	return Config{
		Namespace: "jchen",
		Timezone:  "America/New_York",
		Models: Models{
			Defaults: ModelDefaults{Disable1MContext: true, AutoCompact: "auto"},
			Default:  "claude-opus-5-5",
		},
		Posting: Posting{MyPRs: ModeManual, OthersPRs: ModeManual},
		Review:  Review{IncludeTeamRequests: true, StaleAfter: Duration(48 * time.Hour)},
		Fixer: Fixer{
			HandleCIFailures: true, HandleMergeConflicts: true,
			RerunFlakyOnce: true, RespondToHumanComments: true,
		},
		Assigner: Assigner{
			MaxDiffChars:   20_000,
			SensitivePaths: []string{".github/workflows/**", "Makefile", "go.mod", "Dockerfile"},
		},
		CIApprover: CIApprover{
			Mode: "suggest", Scope: "reviewed", MaxDiffChars: 40_000,
			MinAccountAge: Duration(30 * 24 * time.Hour),
			CIPaths: []string{".github/**", "scripts/ci-*", "k8s/ci/**", "**/Makefile", "**/*.mk",
				"**/Dockerfile*", ".golangci*"},
			DependencyPaths: []string{"**/go.mod", "**/go.sum", "**/package.json", "**/package-lock.json",
				"**/npm-shrinkwrap.json", "**/requirements*.txt", "**/pyproject.toml"},
			InertPaths: []string{"**/*.md"},
		},
		Issues: Issues{Backfill: true, AskTimeout: Duration(72 * time.Hour), HandOff: true, Reviewers: 2},
		Limits: Limits{
			AgentJobs: 8, SandboxJobs: 8, CallsPerRun: 20,
			AgentTimeout: Duration(60 * time.Minute), TestTimeout: Duration(15 * time.Minute),
		},
		Alerts: Alerts{Sink: SinkNone, SlackWebhookEnv: "SLACK_WEBHOOK_URL", QuietHours: "20:00-08:00"},
		Retention: Retention{
			RunDirs: Duration(30 * 24 * time.Hour), Audit: Duration(90 * 24 * time.Hour),
			ClosedState: Duration(90 * 24 * time.Hour),
		},
		Cluster: Cluster{
			PVC: "jingles-data", DataDir: "/data", AgentServiceAccount: "jingles-agent",
			ControllerInternalURL: "http://jingles-controller-internal:8081",
			HealthPort:            8080, SandboxAPIPort: 8081, APIProxyPort: 8082,
			JobTTL:    Duration(time.Hour),
			ConfigMap: "jingles-config", AgentsLabel: "jingles.io/agents", AgentsKept: 5,
			AgentResources: Resources{
				Requests: map[string]string{"cpu": "500m", "memory": "1Gi"},
				Limits:   map[string]string{"cpu": "2", "memory": "4Gi"},
			},
			SandboxResources: Resources{
				Requests: map[string]string{"cpu": "1", "memory": "2Gi"},
				Limits:   map[string]string{"cpu": "4", "memory": "8Gi"},
			},
			SandboxWorktreeSize: "10Gi",
			RunCacheSize:        "5Gi",
		},
	}
}

// Load reads and validates path, else $JINGLES_CONFIG, else DefaultConfigPath.
func Load(path string) (*Config, error) {
	if path == "" {
		path = os.Getenv(EnvConfig)
	}
	if path == "" {
		path = DefaultConfigPath
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	cfg, err := Parse(b)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return cfg, nil
}

// Parse decodes and validates one config document. Unknown keys are errors, so a
// typo fails loudly instead of falling back to a default.
func Parse(b []byte) (*Config, error) {
	cfg := defaults()
	// yaml.v3 merges maps into the defaults (resources keep keys the file leaves
	// out) and replaces lists.
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("config is empty")
		}
		return nil, err
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Location is the configured time zone.
func (c *Config) Location() *time.Location { return c.loc }

// IsMine reports whether login is the owner's (GitHub logins ignore case).
func (c *Config) IsMine(login string) bool { return strings.EqualFold(login, c.Owner) }

// PostingMode is the mode for a subject by its author.
func (c *Config) PostingMode(author string) Mode {
	if c.IsMine(author) {
		return c.Posting.MyPRs
	}
	return c.Posting.OthersPRs
}

// ModelFor is the model to send to LiteLLM for an agent, after alias translation.
// fileModel is the agent file's model:, which wins unless it is "inherit" or "".
func (c *Config) ModelFor(agent, fileModel string) string {
	m := fileModel
	if m == "" || m == "inherit" {
		m = c.Models.Agents[agent]
	}
	if m == "" {
		m = c.Models.Default
	}
	if alias, ok := c.LLM.LiteLLMAliases[m]; ok {
		return alias
	}
	return m
}

// CommitIdentity is the (name, email) the fixer's commits are authored with.
func (c *Config) CommitIdentity() (string, string) {
	name, email := c.Fixer.CommitName, c.Fixer.CommitEmail
	if name == "" {
		name = c.Owner
	}
	if email == "" {
		email = c.Owner + "@users.noreply.github.com"
	}
	return name, email
}

// GrantRepos is the repos an agent's watch runs over: its grant's, or every
// watched repo.
func (c *Config) GrantRepos(agent string) []string {
	if g := c.Agents[agent]; g != nil && len(g.Repos) > 0 {
		return g.Repos
	}
	return c.Repos
}

// CallLimit is the most successful calls of one grant entry per run.
func (c *Config) CallLimit(e GrantEntry) int {
	if e.Max > 0 {
		return e.Max
	}
	return c.Limits.CallsPerRun
}

// InQuietHours reports whether t falls in the quiet hours, when pings wait.
func (c *Config) InQuietHours(t time.Time) bool {
	if c.quiet == nil {
		return false
	}
	return c.quiet.contains(t.In(c.loc))
}

// SlackWebhookURL reads the webhook URL from its env var. Errors never include
// the URL, which is a secret.
func (c *Config) SlackWebhookURL() (string, error) {
	url := os.Getenv(c.Alerts.SlackWebhookEnv)
	if !strings.HasPrefix(url, slackWebhookURL) {
		return "", fmt.Errorf("%s must start with %s", c.Alerts.SlackWebhookEnv, slackWebhookURL)
	}
	return url, nil
}

// Grant says what may be done on an agent's behalf with Jingles' tokens.
type Grant struct {
	// Subjects is the CEL predicate a subject must meet before a run starts and on
	// every call; absent means every subject the agent's watch finds.
	Subjects policy.Expr  `yaml:"subjects"`
	Repos    []string     `yaml:"repos"`
	Read     []GrantEntry `yaml:"read"` // no scopes; max and target as in act:
	Act      []GrantEntry `yaml:"act"`
}

// ReadEntry is the grant's read: entry for action, or nil.
func (g *Grant) ReadEntry(action string) *GrantEntry { return entry(g.Read, action) }

// ActEntry is the grant's act: entry for action, or nil.
func (g *Grant) ActEntry(action string) *GrantEntry { return entry(g.Act, action) }

func entry(es []GrantEntry, action string) *GrantEntry {
	for i := range es {
		if es[i].Action == action {
			return &es[i]
		}
	}
	return nil
}

// RepoWide reports whether any entry may name another number in the subject's
// repo (target: repo).
func (g *Grant) RepoWide() bool {
	for _, es := range [][]GrantEntry{g.Read, g.Act} {
		for _, e := range es {
			if e.Target == TargetRepo {
				return true
			}
		}
	}
	return false
}

// Grant entry targets.
const (
	TargetSubject = "subject" // the default: only the run's subject
	TargetRepo    = "repo"    // anywhere in the subject's repo, say issue.create
)

// GrantEntry is one read: or act: entry, written as `action`, `action: scope`, or
// `action: {scope, max, target}`.
type GrantEntry struct {
	Action string
	Scope  string // "" for none
	Max    int    // 0 means Limits.CallsPerRun
	Target string // TargetSubject or TargetRepo
}

// Action is one resource.action of the vocabulary.
type Action struct {
	REST       []RESTRoute    `yaml:"rest"`
	GraphQL    []GraphQLRoute `yaml:"graphql"`
	BodyFields []string       `yaml:"body_fields"` // fields that get markers, e.g. comments[].body
	Builtin    string         `yaml:"builtin"`     // review-delivery, push, or create-ref
	// RedirectHosts are hosts a read may follow redirects to (Actions logs).
	RedirectHosts []string `yaml:"redirect_hosts"`
	// Token public makes a read go out with the public token (anonymous when none
	// is configured) to a repo outside the watched ones, any number in it: public
	// data, which no write and no read of a watched repo ever reaches this way.
	Token string `yaml:"token"`
}

// TokenPublic is the one value of an action's token:.
const TokenPublic = "public"

// Built-ins: the two hardened engine paths.
const (
	BuiltinReviewDelivery = "review-delivery"
	BuiltinPush           = "push"
	BuiltinCreateRef      = "create-ref"
)

// IsRead reports whether the action only reads: GETs and GraphQL queries, no
// built-in. Reads go in a grant's read:, everything else in act:.
func (a *Action) IsRead() bool {
	if a.Builtin != "" || (len(a.REST) == 0 && len(a.GraphQL) == 0) {
		return false
	}
	for _, r := range a.REST {
		if r.Method != "GET" {
			return false
		}
	}
	for _, g := range a.GraphQL {
		if g.Query == "" {
			return false
		}
	}
	return true
}

// RESTRoute matches REST requests by method, path, and a predicate over the body.
type RESTRoute struct {
	Method  string      `yaml:"method"`
	Path    string      `yaml:"path"` // with {repo}, {number}, {id} placeholders
	When    policy.Expr `yaml:"when"`
	Require []string    `yaml:"require"` // body fields that must be present
}

// GraphQLRoute matches one top-level mutation (or, for reads, query) field.
type GraphQLRoute struct {
	Mutation string      `yaml:"mutation"`
	Query    string      `yaml:"query"`
	When     policy.Expr `yaml:"when"`
	// Node maps input variables holding node ids to the type they must resolve to.
	Node map[string]string `yaml:"node"`
}

// Scope narrows an action: read-only fetches, then CEL over them and the request.
type Scope struct {
	Fetch  Named[Fetch]       `yaml:"fetch"` // in order; each may use the ones before it
	Let    Named[policy.Expr] `yaml:"let"`   // in order, after the fetches
	Allow  policy.Expr        `yaml:"allow"`
	Judge  *Judge             `yaml:"judge"`
	Inputs map[string]string  `yaml:"inputs"` // name to shape, for verify
	Verify *Verify            `yaml:"verify"`
}

// Fetch is one read: exactly one of GraphQL, REST, Audit, or Snapshot.
type Fetch struct {
	GraphQL string `yaml:"graphql"`
	// REST is "GET /path", whose {placeholders} are CEL over what came before.
	REST     string      `yaml:"rest"`
	Audit    *AuditFetch `yaml:"audit"`
	Snapshot string      `yaml:"snapshot"` // ci or subject
	// IgnoreChecks names a config key listing checks the ci snapshot leaves out.
	IgnoreChecks string                 `yaml:"ignore_checks"`
	Vars         map[string]policy.Expr `yaml:"vars"`
	Paginate     Paginate               `yaml:"paginate"`
	RetryWhile   *RetryWhile            `yaml:"retry_while"`
}

// Snapshot fetch kinds.
const (
	SnapshotCI      = "ci"
	SnapshotSubject = "subject"
)

// AuditFetch reads the engine's audit log, for example the agent's own latest
// comment that mentioned someone.
type AuditFetch struct {
	Agent    policy.Expr `yaml:"agent"`
	Action   string      `yaml:"action"`
	Mentions policy.Expr `yaml:"mentions"`
	Latest   bool        `yaml:"latest"`
}

// RetryWhile re-runs a fetch while Expr holds, for lazily computed fields like
// mergeable.
type RetryWhile struct {
	Expr  policy.Expr `yaml:"expr"`
	Times int         `yaml:"times"`
	Every Duration    `yaml:"every"`
}

// Judge is one LLM call with no tools, run only after allow holds.
type Judge struct {
	SkipIf   policy.Expr `yaml:"skip_if"`
	Criteria string      `yaml:"criteria"` // a criteria file in the agents ConfigMap
	Input    policy.Expr `yaml:"input"`
}

// Verify runs a script in a sandbox pod; its exit code is the answer.
type Verify struct {
	Image  string `yaml:"image"` // a key of images:
	Script string `yaml:"script"`
}

// Verify input shapes: values are passed as env vars only after they match.
var InputShapes = map[string]bool{"sha": true, "int": true, "login": true}
