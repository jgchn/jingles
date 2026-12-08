package config

import (
	"errors"
	"fmt"
	"maps"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/policy"
)

var agentNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)

// errs collects validation errors with their paths, so one load reports all of
// them.
type errs []error

func (e *errs) add(path, format string, args ...any) {
	*e = append(*e, fmt.Errorf("%s: %s", path, fmt.Sprintf(format, args...)))
}

func (e *errs) wrap(path string, err error) {
	if err != nil {
		*e = append(*e, fmt.Errorf("%s: %w", path, err))
	}
}

func (c *Config) validate() error {
	var e errs
	if c.Owner == "" {
		e.add("owner", "required")
	}
	loc, err := time.LoadLocation(c.Timezone)
	e.wrap("timezone", err)
	c.loc = loc
	if c.LLM.BaseURL == "" {
		e.add("llm.base_url", "required")
	}
	for _, agent := range sortedKeys(c.Models.LongContext) {
		path := "models.long_context." + agent
		if x := c.Models.LongContext[agent]; x.IsZero() {
			e.add(path, "empty predicate")
		} else {
			e.wrap(path, x.Compile(policy.MustEnv(policy.SubjectVars...), true))
		}
	}
	for name, n := range map[string]int{
		"limits.agent_jobs": c.Limits.AgentJobs, "limits.sandbox_jobs": c.Limits.SandboxJobs,
		"limits.calls_per_run": c.Limits.CallsPerRun, "cluster.agents_kept": c.Cluster.AgentsKept,
	} {
		if n < 1 {
			e.add(name, "must be at least 1")
		}
	}
	for name, d := range map[string]Duration{
		"retention.run_dirs": c.Retention.RunDirs, "retention.audit": c.Retention.Audit,
		"retention.closed_state": c.Retention.ClosedState,
	} {
		if d < 0 {
			e.add(name, "must not be negative")
		}
	}
	ports := map[int]string{}
	for _, p := range []struct {
		name string
		n    int
	}{
		{"cluster.health_port", c.Cluster.HealthPort}, {"cluster.sandbox_api_port", c.Cluster.SandboxAPIPort},
		{"cluster.api_proxy_port", c.Cluster.APIProxyPort}, {"cluster.host_api_port", c.Cluster.HostAPIPort},
	} {
		switch {
		case p.n < 1 || p.n > 65535:
			e.add(p.name, "must be a port, 1 to 65535")
		case ports[p.n] != "":
			e.add(p.name, "is %s's port too", ports[p.n])
		default:
			ports[p.n] = p.name
		}
	}
	if u, err := url.Parse(c.AdapterURL("x")); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" ||
		!strings.Contains(c.Cluster.AdapterURL, "{connection}") {
		e.add("cluster.adapter_url", "want an http URL with {connection} for the connection's name, got %q", c.Cluster.AdapterURL)
	}
	c.validateAgentSettings(&e)
	c.validateAlerts(&e)
	for _, k := range []string{"agent", "sandbox"} {
		if c.Images[k] == "" {
			e.add("images."+k, "required")
		}
	}

	c.values = c.celValues()
	c.connValues = map[string]map[string]any{}
	if len(c.Connections) == 0 {
		e.add("connections", "configure at least one")
	}
	c.resolveLike(&e)
	for _, name := range sortedKeys(c.Connections) {
		c.validateConnection("connections."+name, name, &e)
	}
	for _, name := range sortedKeys(c.Agents) {
		path := "agents." + name
		if !agentNameRE.MatchString(name) {
			e.add(path, "agent names are lowercase words joined by -")
		}
		if len(c.Agents[name]) == 0 {
			e.add(path, "empty grant")
		}
		for _, conn := range sortedKeys(c.Agents[name]) {
			if c.Connections[conn] == nil {
				e.add(path+"."+conn, "no connection %s in connections:", conn)
				continue
			}
			c.validateGrant(path+"."+conn, conn, c.Agents[name][conn], &e)
		}
	}
	return errors.Join(e...)
}

var (
	secretNameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?$`)
	secretRoleRE = regexp.MustCompile(`^[a-z][a-z0-9]*$`)
)

// SecretVolume is an adapter pod's volume for one of its connection's Secrets, a
// DNS label as connection and role names are.
func SecretVolume(conn, role string) string { return "conn-" + conn + "-" + role }

func (c *Config) validateConnection(path, name string, e *errs) {
	cn := c.Connections[name]
	if cn == nil {
		e.add(path, "empty connection")
		return
	}
	if !core.ValidOrigin(name) {
		e.add(path, "connection names are lowercase words joined by -, as they name subjects' origin")
	}
	switch {
	case cn.Adapter == "":
		e.add(path+".adapter", "required")
	case !core.ValidOrigin(cn.Adapter):
		e.add(path+".adapter", "%q is not an adapter's name", cn.Adapter)
	case name != cn.Adapter && !strings.HasPrefix(name, cn.Adapter+"-"):
		// Agent files load without config.yaml, and find a source's adapter by its
		// connection's name alone.
		e.add(path, "a connection of adapter %s is named %s or %s-<suffix>", cn.Adapter, cn.Adapter, cn.Adapter)
	}
	cn.Scope = scopeAlias(path, cn.Scope, &cn.Repos, e)
	for role, secret := range cn.Secrets {
		if !secretRoleRE.MatchString(role) || !secretNameRE.MatchString(secret) || len(secret) > 63 {
			e.add(path+".secrets."+role, "want a lowercase role naming a Secret, got %s: %q", role, secret)
		} else if len(SecretVolume(name, role)) > 63 {
			e.add(path+".secrets."+role, "connection and role names too long for a volume name")
		}
	}
	c.connValues[name] = c.valuesOn(cn)
}

// resolveLike fills in each connection with like: from the connection it names
// (Connection.Like), before either is validated.
func (c *Config) resolveLike(e *errs) {
	for _, name := range sortedKeys(c.Connections) {
		cn := c.Connections[name]
		if cn == nil || cn.Like == "" {
			if cn != nil && len(cn.Agents) > 0 {
				e.add("connections."+name+".agents", "only a connection with like: takes agents:")
			}
			continue
		}
		path := "connections." + name + ".like"
		base := c.Connections[cn.Like]
		switch {
		case cn.Like == name:
			e.add(path, "a connection cannot be like itself")
			continue
		case base == nil:
			e.add(path, "no connection %s in connections:", cn.Like)
			continue
		case base.Like != "":
			e.add(path, "%s is itself like %s; name %s", cn.Like, base.Like, base.Like)
			continue
		case cn.Adapter == "":
			cn.Adapter = base.Adapter
		case cn.Adapter != base.Adapter:
			e.add(path, "%s is a %s connection, not %s", cn.Like, base.Adapter, cn.Adapter)
			continue
		}
		if len(cn.Actions) == 0 {
			cn.Actions = maps.Clone(base.Actions)
		}
		if len(cn.Scopes) == 0 {
			cn.Scopes = maps.Clone(base.Scopes)
		}
		if cn.Settings == nil {
			cn.Settings = maps.Clone(base.Settings)
		}
		for _, agent := range sortedKeys(c.Agents) {
			g := c.Agents[agent][cn.Like]
			if g == nil || c.Agents[agent][name] != nil || (len(cn.Agents) > 0 && !slices.Contains(cn.Agents, agent)) {
				continue
			}
			// A copy, since validateGrant fills in its entries; scope: names part
			// of Like's scope, so it stays there.
			cp := *g
			cp.Scope, cp.Repos = nil, nil
			cp.Read, cp.Act = slices.Clone(g.Read), slices.Clone(g.Act)
			c.Agents[agent][name] = &cp
		}
	}
}

// scopeAlias is scope, or the deprecated repos: in its place, which it clears;
// both is an error.
func scopeAlias(path string, scope []string, repos *[]string, e *errs) []string {
	switch {
	case len(*repos) > 0 && len(scope) > 0:
		e.add(path, "scope and the deprecated repos: write scope: alone")
	case len(*repos) > 0:
		scope = *repos
	}
	*repos = nil
	return scope
}

// unjoin is a joined error's errors; nil for nil.
func unjoin(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	if err == nil {
		return nil
	}
	return []error{err}
}

// CheckAgent checks agent's grants against its source, the join of an agent file
// and config.yaml: source names connection conn (adapter adp, subjects of kind),
// or conn is "" for an agent without a source. Its subjects: is checked against
// the kind's schema, and every grant on another connection must say what it may
// reach, as nothing there is bound to the subject.
func (c *Config) CheckAgent(agent, conn, adp string, kind core.SubjectKind) error {
	var e errs
	grants := c.Agents[agent]
	var sources []string // conn and the connections like it the agent watches
	if conn != "" {
		sources = []string{conn}
		cn := c.Connections[conn]
		switch {
		case cn == nil:
			e.add(agent, "source.connection %s is not in config.yaml's connections:", conn)
		case cn.Adapter != adp:
			e.add(agent, "source.connection %s is a %s connection, not %s", conn, cn.Adapter, adp)
		default:
			sources = c.SourceConnections(agent, conn)
		}
	}
	if x := c.Models.LongContext[agent]; !x.IsZero() && conn != "" {
		if schema, ok := c.schema(conn, kind); ok {
			y := *x // a copy, as for subjects: below
			e.wrap("models.long_context."+agent,
				y.CompileFields(policy.MustEnv(policy.SubjectVars...), true, map[string]adapter.Type{policy.VarSubject: schema.Type()}))
		}
	}
	for _, src := range sources {
		if g := grants[src]; g != nil && !g.Subjects.IsZero() {
			if schema, ok := c.schema(src, kind); ok {
				// A copy, so the shared, compiled program stays the one load made.
				x := g.Subjects
				e.wrap(fmt.Sprintf("agents.%s.%s.subjects", agent, src),
					x.CompileFields(policy.MustEnv(policy.SubjectVars...), true, map[string]adapter.Type{policy.VarSubject: schema.Type()}))
			}
		}
	}
	for _, other := range sortedKeys(grants) {
		g := grants[other]
		if slices.Contains(sources, other) || g == nil {
			continue
		}
		path := fmt.Sprintf("agents.%s.%s", agent, other)
		if !g.Subjects.IsZero() {
			e.add(path+".subjects", "only the source's connection (%s) has subjects", orNone(conn))
		}
		for i, en := range g.Read {
			a := c.Actions(other)[en.Action]
			if (en.Target == "" || en.Target == TargetSubject) && !ownTarget(a) {
				e.add(fmt.Sprintf("%s.read[%d]", path, i), "%s is off the subject's connection (%s), so it needs a target:%s", en.Action, orNone(conn), targetChoices(a))
			}
		}
		for i, en := range g.Act {
			if ownTarget(c.Actions(other)[en.Action]) {
				continue
			}
			if s, ok := c.Scopes(other)[en.Scope]; !ok || s.Target == "" {
				e.add(fmt.Sprintf("%s.act[%d]", path, i), "%s is off the subject's connection (%s), so it needs a scope that names its target", en.Action, orNone(conn))
			}
		}
	}
	return errors.Join(e...)
}

// ownTarget reports whether an action names what it reaches itself, so a grant
// of it off the subject's connection needs no target: or scope: a post to one
// of the connection's webhooks, or a read of the engine's own data (which has
// no scope to bind to and is read whole, bounded by the API's window).
// An unknown action's zero spec names none.
func ownTarget(a adapter.ActionSpec) bool { return a.Target != "" }

// targetChoices lists the targets a grant entry of a may name, for a message.
func targetChoices(a adapter.ActionSpec) string {
	if len(a.Targets) == 0 {
		return " (it has none)"
	}
	return " " + strings.Join(slices.Sorted(maps.Keys(a.Targets)), " or ")
}

func orNone(conn string) string {
	if conn == "" {
		return "none"
	}
	return conn
}

// validateAlerts moves the deprecated webhook: or issue: to to:. What to: may
// be is the connection's adapter's to check (Checked).
func (c *Config) validateAlerts(e *errs) {
	a := &c.Alerts
	switch old := a.Webhook + a.Issue; {
	case a.Webhook != "" && a.Issue != "":
		e.add("alerts", "webhook and issue are both deprecated spellings of to: write to: alone")
	case old != "" && a.To != "":
		e.add("alerts", "to and the deprecated webhook or issue: write to: alone")
	case old != "":
		a.To, a.Webhook, a.Issue = old, "", ""
	}
	switch {
	case a.Connection == "":
		if a.To != "" {
			e.add("alerts.connection", "required with to")
		}
	case c.Connections[a.Connection] == nil:
		e.add("alerts.connection", "no connection %s in connections:", a.Connection)
	case a.To == "":
		e.add("alerts.to", "required with connection")
	}
	if a.QuietHours != "" {
		r, err := parseTimeRange(a.QuietHours)
		e.wrap("alerts.quiet_hours", err)
		c.quiet = r
	}
}

// validateGrant checks what a grant says on its own; checkGrant, what it
// names of its connection's adapter.
func (c *Config) validateGrant(path, conn string, g *Grant, e *errs) {
	if g == nil {
		e.add(path, "empty grant")
		return
	}
	if !g.Subjects.IsZero() {
		e.wrap(path+".subjects", g.Subjects.Compile(policy.MustEnv(policy.SubjectVars...), true))
	}
	g.Scope = scopeAlias(path, g.Scope, &g.Repos, e)
	for i, s := range g.Scope {
		if !slices.Contains(c.Scope(conn), s) {
			e.add(fmt.Sprintf("%s.scope[%d]", path, i), "%q is not in connection %s's scope", s, conn)
		}
	}
	// The grant's target is the default of its entries; what a target may be is
	// the action's (checkGrant).
	for _, es := range [][]GrantEntry{g.Read, g.Act} {
		for i := range es {
			if es[i].Target == "" {
				es[i].Target = g.Target
			}
		}
	}
	for _, x := range []struct {
		name string
		es   []GrantEntry
	}{{"read", g.Read}, {"act", g.Act}} {
		for i, en := range x.es {
			p := fmt.Sprintf("%s.%s[%d]", path, x.name, i)
			if x.name == "read" && en.Scope != "" {
				e.add(p, "reads take no scope")
			}
			if slices.IndexFunc(x.es, func(o GrantEntry) bool { return o.Action == en.Action }) != i {
				// Two entries for one action would make matching ambiguous.
				e.add(p, "%s is granted twice", en.Action)
			}
		}
	}
}

// checkGrant checks a grant against its connection's vocabulary, and its
// subjects: against the kinds of the connection's adapter: the agent's kind is
// known only with its file (CheckAgent), so here the predicate must fit at
// least one.
func (c *Config) checkGrant(path, conn string, g *Grant, e *errs) {
	if !g.Subjects.IsZero() {
		env := policy.MustEnv(policy.SubjectVars...)
		var err error
		for _, k := range c.kinds[conn] {
			x := g.Subjects
			if err = x.CompileFields(env, true, map[string]adapter.Type{policy.VarSubject: k.Type()}); err == nil {
				break
			}
		}
		e.wrap(path+".subjects", err)
	}
	actions, scopes := c.Actions(conn), c.Scopes(conn)
	// An entry's target is subject or one its action names.
	target := func(p string, en GrantEntry, a adapter.ActionSpec) {
		if _, ok := a.Targets[en.Target]; en.Target != "" && en.Target != TargetSubject && !ok {
			e.add(p, "target must be subject or one of %s's targets:%s, got %q", en.Action, targetChoices(a), en.Target)
		}
	}
	for i, en := range g.Read {
		p := fmt.Sprintf("%s.read[%d]", path, i)
		switch a, ok := actions[en.Action]; {
		case !ok:
			e.add(p, "unknown action %q", en.Action)
		case !a.Read:
			e.add(p, "%s is not a read action; grant it under act:", en.Action)
		default:
			target(p, en, a)
		}
	}
	for i, en := range g.Act {
		p := fmt.Sprintf("%s.act[%d]", path, i)
		switch a, ok := actions[en.Action]; {
		case !ok:
			e.add(p, "unknown action %q", en.Action)
		case a.Read:
			e.add(p, "%s is a read action; grant it under read:", en.Action)
		default:
			target(p, en, a)
		}
		if _, ok := scopes[en.Scope]; en.Scope != "" && !ok {
			e.add(p, "unknown scope %q", en.Scope)
		}
	}
}

type timeRange struct{ start, end int } // minutes after midnight

func parseTimeRange(s string) (*timeRange, error) {
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return nil, fmt.Errorf("invalid time range %q; use HH:MM-HH:MM", s)
	}
	start, err1 := time.Parse("15:04", strings.TrimSpace(a))
	end, err2 := time.Parse("15:04", strings.TrimSpace(b))
	if err1 != nil || err2 != nil {
		return nil, fmt.Errorf("invalid time range %q; use HH:MM-HH:MM", s)
	}
	return &timeRange{start.Hour()*60 + start.Minute(), end.Hour()*60 + end.Minute()}, nil
}

// contains reports whether t's local time of day is in the range, which may wrap
// past midnight.
func (r *timeRange) contains(t time.Time) bool {
	m := t.Hour()*60 + t.Minute()
	if r.start <= r.end {
		return m >= r.start && m < r.end
	}
	return m >= r.start || m < r.end
}

// validateAgentSettings refuses an agent setting that CEL's config would see in
// place of an engine setting or a connection's, since they share its top. What
// the settings hold is the agents' to check.
func (c *Config) validateAgentSettings(e *errs) {
	engine := toCEL(reflect.ValueOf(*c)).(map[string]any)
	for _, k := range sortedKeys(c.AgentSettings) {
		if _, ok := engine[k]; ok || k == "scope" {
			e.add("agent_settings."+k, "is an engine setting's name")
		}
		for _, name := range sortedKeys(c.Connections) {
			if _, ok := c.Connections[name].Settings[k]; ok {
				e.add("agent_settings."+k, "is a setting of connection %s too", name)
			}
		}
	}
}
