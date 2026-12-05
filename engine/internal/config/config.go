// Package config is config.yaml: the engine's settings, the connections (each
// with its repos, settings, action vocabulary, and scopes), and the agents'
// grants, grouped by connection. A connection's actions and scopes are its
// adapter's to parse and check (Info.Actions); config keeps them as written and
// holds the vocabulary the adapter returned, which grants are checked against.
// Secrets never live in it; they come from the environment variables populated
// from the jingles-* Secrets.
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
	"maps"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"
	_ "time/tzdata" // the image is static and may have no zoneinfo

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/policy"
	engadapter "github.com/jgchn/jingles/engine/internal/adapter"
)

// Paths and environment variables.
const (
	EnvConfig         = "JINGLES_CONFIG" // path to config.yaml
	DefaultConfigPath = "/etc/jingles/config.yaml"
	EnvLiteLLMKey     = "LITELLM_KEY"
	// ConnectionSecretsDir holds each connection's Secrets in the controller, one
	// directory per role: <dir>/<connection>/<role>/<key>. Only the controller
	// mounts them; run pods never do.
	ConnectionSecretsDir = "/var/run/jingles/connections"
	// AdapterTokensDir holds each connection's adapter token in the controller:
	// <dir>/<connection>/token, the key of its Secret jingles-adapter-<connection>.
	// The token is how the host API tells which connection calls it.
	AdapterTokensDir = "/var/run/jingles/adapters"
)

// Config is config.yaml after defaults and validation.
type Config struct {
	Owner     string `yaml:"owner"`
	Namespace string `yaml:"namespace"`
	Timezone  string `yaml:"timezone"`
	// Paused stops new runs from starting, as the engine's paused kv flag does;
	// queued runs wait. A config change, since the control issue is gone.
	Paused     bool       `yaml:"paused"`
	Models     Models     `yaml:"models"`
	LLM        LLM        `yaml:"llm"`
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
	Images map[string]string `yaml:"images"`
	// Connections are the configured uses of adapters, by name; the name is the
	// origin of the subjects they list.
	Connections map[string]*Connection `yaml:"connections"`
	Agents      map[string]AgentGrants `yaml:"agents"`

	loc    *time.Location
	quiet  *timeRange
	values map[string]any // the settings, without connections and agents
	// connValues is values as seen from each connection: its repos and settings
	// added at the top, so config.review.approve keeps reading as before.
	connValues map[string]map[string]any
	// checks is what its adapters said of it (Checked); nil before.
	checks *checks
	kinds  map[string][]adapter.KindSchema // each origin's, as its adapter reported them
}

// Connection is one configured use of an adapter: its Secrets, repos, settings,
// action vocabulary, and scopes.
type Connection struct {
	Adapter string `yaml:"adapter"`
	// Secrets maps a role (write, read) to the Kubernetes Secret holding it,
	// mounted under ConnectionSecretsDir.
	Secrets map[string]string `yaml:"secrets"`
	Repos   []string          `yaml:"repos"`
	// Settings are the adapter's, which only it reads: as written, and once
	// its adapter checked them (Checked), as it returned them (with defaults).
	Settings map[string]any `yaml:"settings"`
	// Actions and Scopes are as written, for the adapter to parse.
	Actions Definitions `yaml:"actions"`
	Scopes  Definitions `yaml:"scopes"`
	// Vocabulary is what the adapter's check returned for them (Checked).
	Vocabulary adapter.Vocabulary `yaml:"-"`
}

// AgentGrants is one agent's grant, by connection name.
type AgentGrants map[string]*Grant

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
	// StaleAfter: a subject with no human activity this long goes dormant.
	StaleAfter Duration `yaml:"stale_after"`
}

// Alerts is where alerts and pings go: a connection, through its adapter's
// Notifier, so no credential lives outside a connection.
type Alerts struct {
	// Connection is the connection they go through; "" only logs them.
	Connection string `yaml:"connection"`
	// Webhook is a Slack connection's webhook: one of its secret roles.
	Webhook string `yaml:"webhook"`
	// Issue is a GitHub connection's issue, "owner/repo#number", commented on
	// with that connection's write token.
	Issue      string `yaml:"issue"`
	QuietHours string `yaml:"quiet_hours"` // "HH:MM-HH:MM" local time, may wrap; "" disables
}

// To is the alerts' destination on their connection, as its Notifier takes it.
func (a Alerts) To() string { return a.Webhook + a.Issue }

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
	PVC                   string `yaml:"pvc"`
	DataDir               string `yaml:"data_dir"`
	AgentServiceAccount   string `yaml:"agent_service_account"`
	ControllerInternalURL string `yaml:"controller_internal_url"`
	HealthPort            int    `yaml:"health_port"`
	SandboxAPIPort        int    `yaml:"sandbox_api_port"`
	APIProxyPort          int    `yaml:"api_proxy_port"`
	HostAPIPort           int    `yaml:"host_api_port"` // adapters' calls back to the controller
	// AdapterURL is where each connection's adapter is reached, with
	// {connection} for the connection's name.
	AdapterURL          string    `yaml:"adapter_url"`
	JobTTL              Duration  `yaml:"job_ttl"`
	ConfigMap           string    `yaml:"config_map"`   // jingles-config, mounted at /etc/jingles
	AgentsLabel         string    `yaml:"agents_label"` // marks the agents ConfigMaps
	AgentsKept          int       `yaml:"agents_kept"`  // newest agents ConfigMaps kept besides pinned ones
	AgentResources      Resources `yaml:"agent_resources"`
	SandboxResources    Resources `yaml:"sandbox_resources"`
	SandboxWorktreeSize string    `yaml:"sandbox_worktree_size"`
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
			AgentJobs: 8, SandboxJobs: 8, CallsPerRun: 20, StaleAfter: Duration(48 * time.Hour),
			AgentTimeout: Duration(60 * time.Minute), TestTimeout: Duration(15 * time.Minute),
		},
		Alerts: Alerts{QuietHours: "20:00-08:00"},
		Retention: Retention{
			RunDirs: Duration(30 * 24 * time.Hour), Audit: Duration(90 * 24 * time.Hour),
			ClosedState: Duration(90 * 24 * time.Hour),
		},
		Cluster: Cluster{
			PVC: "jingles-data", DataDir: "/data", AgentServiceAccount: "jingles-agent",
			ControllerInternalURL: "http://jingles-controller-internal:8081",
			HealthPort:            8080, SandboxAPIPort: 8081, APIProxyPort: 8082, HostAPIPort: 8083,
			AdapterURL: "http://jingles-adapter-{connection}:8090",
			JobTTL:     Duration(time.Hour),
			ConfigMap:  "jingles-config", AgentsLabel: "jingles.io/agents", AgentsKept: 5,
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

// Settings is connection conn's settings, as its adapter's check returned
// them; nil when conn is not configured.
func (c *Config) Settings(conn string) map[string]any {
	if cn := c.Connections[conn]; cn != nil {
		return cn.Settings
	}
	return nil
}

// Origins are what subjects may come from, and what adapters run for: the
// connections, sorted, then the built-in adapters.
func (c *Config) Origins() []string {
	return append(slices.Sorted(maps.Keys(c.Connections)), engadapter.Builtins...)
}

// Adapters are the origins' adapters, by origin: each connection's, and each
// built-in its own.
func (c *Config) Adapters() map[string]string {
	out := map[string]string{}
	for name, cn := range c.Connections {
		out[name] = cn.Adapter
	}
	for _, name := range engadapter.Builtins {
		out[name] = name
	}
	return out
}

// AdapterURL is where connection conn's adapter is reached.
func (c *Config) AdapterURL(conn string) string {
	return strings.ReplaceAll(c.Cluster.AdapterURL, "{connection}", conn)
}

// Repos is connection conn's repos.
func (c *Config) Repos(conn string) []string {
	if cn := c.Connections[conn]; cn != nil {
		return cn.Repos
	}
	return nil
}

// Grant is agent's grant on connection conn, or nil.
func (c *Config) Grant(agent, conn string) *Grant { return c.Agents[agent][conn] }

// Actions is connection conn's action vocabulary, or a built-in API's (the
// jingles API), which has no connection, as their adapters' checks returned it.
func (c *Config) Actions(conn string) map[string]adapter.ActionSpec {
	if cn := c.Connections[conn]; cn != nil {
		return cn.Vocabulary.Actions
	}
	if c.checks != nil {
		return c.checks.builtins[conn].Actions
	}
	return nil
}

// Scopes is connection conn's scopes.
func (c *Config) Scopes(conn string) map[string]adapter.ScopeSpec {
	if cn := c.Connections[conn]; cn != nil {
		return cn.Vocabulary.Scopes
	}
	return nil
}

// AdapterGrant is agent's grant on conn as its adapter sees it, with every
// entry's target resolved (the entry's, else the grant's) and every write's max
// (the entry's, else Limits.CallsPerRun). A read without a max is not counted.
// A scope's target is not folded in: it applies only off the subject's
// connection, which only the call knows.
func (c *Config) AdapterGrant(agent, conn string) adapter.Grant {
	g := c.Grant(agent, conn)
	out := adapter.Grant{Agent: agent}
	if g == nil {
		return out
	}
	out.Subjects = strings.TrimSpace(g.Subjects.Source)
	out.Repos = g.Repos
	conv := func(es []GrantEntry, write bool) []adapter.Act {
		l := make([]adapter.Act, len(es))
		for i, e := range es {
			l[i] = adapter.Act{Action: e.Action, Scope: e.Scope, Max: e.Max, Target: e.Target}
			if write {
				l[i].Max = c.CallLimit(e)
			}
		}
		return l
	}
	out.Read, out.Act = conv(g.Read, false), conv(g.Act, true)
	return out
}

// AdapterConnection is what connection name is opened with, apart from its
// secrets, which the controller reads from their mounts: the owner, its repos,
// settings, CEL values, actions and scopes as written, and each agent's grant
// on it. ok is false when there is no such connection.
func (c *Config) AdapterConnection(name string) (adapterName string, conn adapter.Connection, ok bool) {
	cn := c.Connections[name]
	if cn == nil {
		return "", adapter.Connection{}, false
	}
	conn = adapter.Connection{
		Name: name, Owner: c.Owner, Repos: cn.Repos, Values: c.Values(name),
		Settings: toCEL(reflect.ValueOf(cn.Settings)).(map[string]any),
		Actions:  cn.Actions, Scopes: cn.Scopes, Grants: map[string]adapter.Grant{},
	}
	for agent, grants := range c.Agents {
		if grants[name] != nil {
			conn.Grants[agent] = c.AdapterGrant(agent, name)
		}
	}
	return cn.Adapter, conn, true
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

// GrantRepos is the repos an agent's watch on conn runs over: its grant's, or
// every repo of the connection.
func (c *Config) GrantRepos(agent, conn string) []string {
	if g := c.Grant(agent, conn); g != nil && len(g.Repos) > 0 {
		return g.Repos
	}
	return c.Repos(conn)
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

// Grant says what may be done on an agent's behalf on one connection.
type Grant struct {
	// Subjects is the CEL predicate a subject must meet before a run starts and on
	// every call; absent means every subject the agent's watch finds. Only the
	// agent's source connection has one.
	Subjects policy.Expr  `yaml:"subjects"`
	Repos    []string     `yaml:"repos"`
	Read     []GrantEntry `yaml:"read"` // no scopes; max and target as in act:
	Act      []GrantEntry `yaml:"act"`
	// Target is the default target of the entries that name none: target: repo
	// lets a grant off the subject's connection read within its repos.
	Target string `yaml:"target"`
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

// Grant entry targets. On the subject's own connection an entry is bound to the
// subject, and repo widens it to the subject's repo. On any other connection
// there is no subject to bind to, so an entry must name its reach: a read
// target: repo (the connection's repos), a write a scope with a target.
const (
	TargetSubject = adapter.TargetSubject // the default: only the run's subject
	TargetRepo    = adapter.TargetRepo    // the subject's repo, or off its connection the connection's repos
)

// GrantEntry is one read: or act: entry, written as `action`, `action: scope`, or
// `action: {scope, max, target}`.
type GrantEntry struct {
	Action string
	Scope  string // "" for none
	Max    int    // 0 means Limits.CallsPerRun
	Target string // TargetSubject or TargetRepo
}
