// Package config is config.yaml: the engine's settings, the agents' settings
// (free-form: the engine never reads them, only hands them to CEL and runs), the
// connections (each with its repos, settings, action vocabulary, and scopes), and
// the agents' grants, grouped by connection. A connection's actions and scopes are its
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
	"cmp"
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
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/policy"
)

// Paths and environment variables.
const (
	EnvConfig         = "JINGLES_CONFIG" // path to config.yaml
	DefaultConfigPath = "/etc/jingles/config.yaml"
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
	// queued runs wait. Pausing and resuming are config changes.
	Paused    bool      `yaml:"paused"`
	Models    Models    `yaml:"models"`
	LLM       LLM       `yaml:"llm"`
	Commit    Commit    `yaml:"commit"`
	Limits    Limits    `yaml:"limits"`
	Alerts    Alerts    `yaml:"alerts"`
	Retention Retention `yaml:"retention"`
	Cluster   Cluster   `yaml:"cluster"`
	// AgentSettings are the agents' own settings (fixer.handle_ci_failures,
	// ci_rerunner.max_reruns), as written: CEL's config and a run's context see
	// them at the top, beside the engine's, and nothing else reads them, so a new
	// one needs no engine change. A string that reads as a duration ("3d") is one.
	AgentSettings map[string]any `yaml:"agent_settings"`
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
	// connValues is values as seen from each connection: its scope and settings
	// added at the top, so config.review.approve keeps reading as before.
	connValues map[string]map[string]any
	// checks is what its adapters said of it (Checked); nil before.
	checks *checks
	kinds  map[string][]adapter.KindSchema // each origin's, as its adapter reported them
}

// Connection is one configured use of an adapter: its Secrets, scope, settings,
// action vocabulary, and scopes.
type Connection struct {
	Adapter string `yaml:"adapter"`
	// Secrets maps a role (write, read) to the Kubernetes Secret holding it,
	// which only the connection's adapter pod mounts.
	Secrets map[string]string `yaml:"secrets"`
	// Scope is what the connection reaches, strings its adapter interprets
	// (such as repo names). Repos is its deprecated spelling, which load moves
	// to Scope.
	Scope []string `yaml:"scope"`
	Repos []string `yaml:"repos"`
	// Settings are the adapter's, which only it reads: as written, and once
	// its adapter checked them (Checked), as it returned them (with defaults).
	Settings map[string]any `yaml:"settings"`
	// Actions and Scopes are as written, for the adapter to parse.
	Actions Definitions `yaml:"actions"`
	Scopes  Definitions `yaml:"scopes"`
	// Vocabulary is what the adapter's check returned for them (Checked).
	Vocabulary adapter.Vocabulary `yaml:"-"`
	// Like makes this connection another use of connection Like's adapter, such
	// as a second organization with tokens of its own. Load gives it
	// Like's actions, scopes, and settings where it sets none, and each agent's
	// grant on Like (without the grant's scope:) where the agent has none here.
	// Agents, when set, limits the copied grants to those agents; one with no
	// grant on Like gets none. An agent whose source is Like watches this
	// connection too, under its grant here.
	Like   string   `yaml:"like"`
	Agents []string `yaml:"agents"`
}

// SourceConnections are the connections an agent with source connection conn
// watches: conn, and each connection like conn that the agent has a grant on.
func (c *Config) SourceConnections(agent, conn string) []string {
	out := []string{conn}
	for _, name := range sortedKeys(c.Connections) {
		if c.Connections[name].Like == conn && c.Grant(agent, name) != nil {
			out = append(out, name)
		}
	}
	return out
}

// AgentGrants is one agent's grant, by connection name.
type AgentGrants map[string]*Grant

type Models struct {
	Defaults ModelDefaults `yaml:"defaults"`
	// Default is the model for agents not listed in Agents and whose file says
	// model: inherit.
	Default string            `yaml:"default"`
	Agents  map[string]string `yaml:"agents"`
	// LongContext is, per agent, a CEL predicate over the run's subject: a run it
	// holds for gets its model's 1M context window, even with disable_1m_context.
	LongContext map[string]*policy.Expr `yaml:"long_context"`
}

type ModelDefaults struct {
	Disable1MContext bool   `yaml:"disable_1m_context"`
	AutoCompact      string `yaml:"auto_compact"`
}

type LLM struct {
	BaseURL        string            `yaml:"base_url"` // LiteLLM proxy root
	LiteLLMAliases map[string]string `yaml:"litellm_aliases"`
}

// Commit is the author of the commits agents with checkout: write make; an
// empty field means the identity the subject's connection's adapter reports,
// else the owner and <owner>@localhost.
type Commit struct {
	Name  string `yaml:"name"`
	Email string `yaml:"email"`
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
	// To is their destination on the connection, as its adapter's Notifier
	// takes it and checks it (such as a webhook's secret role or an issue
	// reference).
	To string `yaml:"to"`
	// Webhook and Issue are deprecated spellings of To, which a load moves
	// there.
	Webhook    string `yaml:"webhook"`
	Issue      string `yaml:"issue"`
	QuietHours string `yaml:"quiet_hours"` // "HH:MM-HH:MM" local time, may wrap; "" disables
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
// connections, sorted. A built-in adapter's connection is one of them, as
// configure writes it.
func (c *Config) Origins() []string { return slices.Sorted(maps.Keys(c.Connections)) }

// Adapters are the origins' adapters, by origin.
func (c *Config) Adapters() map[string]string {
	out := map[string]string{}
	for name, cn := range c.Connections {
		out[name] = cn.Adapter
	}
	return out
}

// Builtin reports whether connection conn's adapter is built in
// (Info.Builtin), as it reported when the config was checked: an agent needs
// no grant entry on it to watch its subjects.
func (c *Config) Builtin(conn string) bool { return c.checks != nil && c.checks.builtin[conn] }

// AdapterURL is where connection conn's adapter is reached.
func (c *Config) AdapterURL(conn string) string {
	return strings.ReplaceAll(c.Cluster.AdapterURL, "{connection}", conn)
}

// Scope is connection conn's scope.
func (c *Config) Scope(conn string) []string {
	if cn := c.Connections[conn]; cn != nil {
		return cn.Scope
	}
	return nil
}

// ScopeLabel is how a run's prompt names connection conn's scope, as its
// adapter reported it (Checked); Scope by default.
func (c *Config) ScopeLabel(conn string) string {
	if c.checks != nil && c.checks.scopeLabels[conn] != "" {
		return c.checks.scopeLabels[conn]
	}
	return "Scope"
}

// Grant is agent's grant on connection conn, or nil.
func (c *Config) Grant(agent, conn string) *Grant { return c.Agents[agent][conn] }

// Actions is connection conn's action vocabulary, as its adapter's check
// returned it.
func (c *Config) Actions(conn string) map[string]adapter.ActionSpec {
	if cn := c.Connections[conn]; cn != nil {
		return cn.Vocabulary.Actions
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
	out.Scope = g.Scope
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
// secrets, which the controller reads from their mounts: the owner, its scope,
// settings, CEL values, actions and scopes as written, and each agent's grant
// on it. ok is false when there is no such connection.
func (c *Config) AdapterConnection(name string) (adapterName string, conn adapter.Connection, ok bool) {
	cn := c.Connections[name]
	if cn == nil {
		return "", adapter.Connection{}, false
	}
	conn = adapter.Connection{
		Name: name, Owner: c.Owner, Scope: cn.Scope, Values: c.Values(name),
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

// LongContextSuffix ends a model name that Claude Code runs with its 1M context
// window.
const LongContextSuffix = "[1m]"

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

// CommitIdentity is who agents' commits are authored as: commit: where it says,
// else reported (the subject connection's, nil for none), else the owner at
// localhost.
func (c *Config) CommitIdentity(reported *core.Identity) core.Identity {
	id := core.Identity{Name: c.Commit.Name, Email: c.Commit.Email}
	if reported == nil {
		reported = &core.Identity{}
	}
	id.Name = cmp.Or(id.Name, reported.Name, c.Owner)
	id.Email = cmp.Or(id.Email, reported.Email, c.Owner+"@localhost")
	return id
}

// GrantScope is the scope an agent's grant on conn reaches: its own, or the
// connection's whole scope.
func (c *Config) GrantScope(agent, conn string) []string {
	if g := c.Grant(agent, conn); g != nil && len(g.Scope) > 0 {
		return g.Scope
	}
	return c.Scope(conn)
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
	Subjects policy.Expr `yaml:"subjects"`
	// Scope is the part of the connection's scope the grant reaches; empty means
	// all of it. Repos is its deprecated spelling, which load moves to Scope.
	Scope []string     `yaml:"scope"`
	Repos []string     `yaml:"repos"`
	Read  []GrantEntry `yaml:"read"` // no scopes; max and target as in act:
	Act   []GrantEntry `yaml:"act"`
	// Target is the default target of the entries that name none (one of an
	// action's Targets, such as one that lets a grant off the subject's
	// connection read within its scope).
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

// TargetSubject is the default grant entry target. On the subject's own
// connection an entry is bound to the subject, and one of its action's Targets
// widens it. On any other connection there is no subject to bind to, so an
// entry must name its reach: a read one of its action's Targets, a write a
// scope with a target.
const TargetSubject = adapter.TargetSubject

// GrantEntry is one read: or act: entry, written as `action`, `action: scope`, or
// `action: {scope, max, target}`.
type GrantEntry struct {
	Action string
	Scope  string // "" for none
	Max    int    // 0 means Limits.CallsPerRun
	Target string // TargetSubject or one of the action's Targets
}
