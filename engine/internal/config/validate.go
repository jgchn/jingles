package config

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/policy"
)

var (
	agentNameRE = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	issueRefRE  = regexp.MustCompile(`^[\w.-]+/[\w.-]+#[1-9]\d*$`)
)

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
	if c.CIApprover.Mode != "suggest" && c.CIApprover.Mode != "auto" {
		e.add("ci_approver.mode", "must be suggest or auto")
	}
	if c.CIApprover.Scope != "reviewed" && c.CIApprover.Scope != "all" {
		e.add("ci_approver.scope", "must be reviewed or all")
	}
	for name, n := range map[string]int{
		"assigner.max_diff_chars": c.Assigner.MaxDiffChars, "ci_approver.max_diff_chars": c.CIApprover.MaxDiffChars,
	} {
		if n < 0 {
			e.add(name, "must not be negative")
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
	if c.Issues.Reviewers < 0 || c.Issues.Reviewers > 10 {
		e.add("issues.reviewers", "must be between 0 and 10")
	}
	for repo := range c.Issues.Repos {
		if !slices.ContainsFunc(sortedKeys(c.Connections), func(n string) bool { return slices.Contains(c.Repos(n), repo) }) {
			e.add("issues.repos."+repo, "not a repo of any connection")
		}
	}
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
			if c.Connections[conn] == nil && builtinActions(conn) == nil {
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

// SecretVolume is the controller's volume for one connection Secret, a DNS label
// as connection and role names are.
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
	info, ok := adapter.Lookup(cn.Adapter)
	switch {
	case cn.Adapter == "":
		e.add(path+".adapter", "required (%s)", strings.Join(adapter.Names(), ", "))
	case !ok:
		e.add(path+".adapter", "unknown adapter %q (%s)", cn.Adapter, strings.Join(adapter.Names(), ", "))
	case info.Builtin:
		e.add(path+".adapter", "%s is built in: agent files use it with no connection", cn.Adapter)
	case adapter.ForConnection(name) != cn.Adapter:
		// Agent files load without config.yaml, and find a source's adapter by its
		// connection's name alone.
		e.add(path, "a connection of adapter %s is named %s or %s-<suffix>", cn.Adapter, cn.Adapter, cn.Adapter)
	}
	for role, secret := range cn.Secrets {
		if !secretRoleRE.MatchString(role) || !secretNameRE.MatchString(secret) || len(secret) > 63 {
			e.add(path+".secrets."+role, "want a lowercase role naming a Secret, got %s: %q", role, secret)
		} else if len(SecretVolume(name, role)) > 63 {
			e.add(path+".secrets."+role, "connection and role names too long for a volume name")
		}
	}
	if ok && info.Settings != nil {
		raw := toCEL(reflect.ValueOf(cn.Settings)).(map[string]any)
		raw["repos"] = toCEL(reflect.ValueOf(cn.Repos))
		set, err := info.Settings(raw)
		if err != nil {
			e.add(path, "%v", err)
		} else {
			delete(set, "repos") // stays in Repos, which grants check against
			cn.Settings = set
		}
	}
	c.connValues[name] = c.valuesOn(cn)
	switch {
	case !ok: // an unknown adapter, reported above
	case info.Actions != nil:
		v, err := info.Actions(adapter.Definitions{
			Actions: cn.Actions, Scopes: cn.Scopes, Secrets: sortedKeys(cn.Secrets),
			Values: c.connValues[name], Images: sortedKeys(c.Images),
		})
		// Each problem's message leads with its path under the connection.
		for _, err := range unjoin(err) {
			*e = append(*e, fmt.Errorf("%s.%w", path, err))
		}
		if err == nil {
			cn.Vocabulary = v
		}
	case len(cn.Actions) > 0 || len(cn.Scopes) > 0:
		e.add(path, "a %s connection has no actions or scopes", cn.Adapter)
	}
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

// subjectFields are the schemas a connection's subjects may have: one per kind
// of its adapter.
func (c *Config) subjectFields(conn string) []map[string]adapter.Type {
	info, ok := adapter.Lookup(c.Connections[conn].Adapter)
	if !ok {
		return nil
	}
	var out []map[string]adapter.Type
	for _, k := range info.Kinds {
		out = append(out, map[string]adapter.Type{policy.VarSubject: k.Type()})
	}
	return out
}

// CheckAgent checks agent's grants against its source, the join of an agent file
// and config.yaml: source names connection conn (adapter adp, subjects of kind),
// or conn is "" for an agent without a source. Its subjects: is checked against
// the kind's schema, and every grant on another connection must say what it may
// reach, as nothing there is bound to the subject.
func (c *Config) CheckAgent(agent, conn, adp string, kind core.SubjectKind) error {
	var e errs
	grants := c.Agents[agent]
	if conn != "" {
		cn := c.Connections[conn]
		switch {
		case cn == nil:
			e.add(agent, "source.connection %s is not in config.yaml's connections:", conn)
		case cn.Adapter != adp:
			e.add(agent, "source.connection %s is a %s connection, not %s", conn, cn.Adapter, adp)
		default:
			info, _ := adapter.Lookup(adp)
			if g := grants[conn]; g != nil && !g.Subjects.IsZero() && info != nil {
				if schema, ok := info.Kind(kind); ok {
					// A copy, so the shared, compiled program stays the one load made.
					x := g.Subjects
					e.wrap(fmt.Sprintf("agents.%s.%s.subjects", agent, conn),
						x.CompileFields(policy.MustEnv(policy.SubjectVars...), true, map[string]adapter.Type{policy.VarSubject: schema.Type()}))
				}
			}
		}
	}
	for _, other := range sortedKeys(grants) {
		g := grants[other]
		if other == conn || g == nil {
			continue
		}
		path := fmt.Sprintf("agents.%s.%s", agent, other)
		if !g.Subjects.IsZero() {
			e.add(path+".subjects", "only the source's connection (%s) has subjects", orNone(conn))
		}
		for i, en := range g.Read {
			if en.Target != TargetRepo && !ownTarget(c.Actions(other)[en.Action]) {
				e.add(fmt.Sprintf("%s.read[%d]", path, i), "%s is off the subject's connection (%s), so it needs target: repo (the connection's repos)", en.Action, orNone(conn))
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
// of it off the subject's connection needs no target: or scope: a Slack post
// (its webhooks), or a jingles API read (the engine's own data, which has no
// repo to bind to and is read whole, bounded by the API's window).
// An unknown action's zero spec names none.
func ownTarget(a adapter.ActionSpec) bool { return a.Target != "" }

func orNone(conn string) string {
	if conn == "" {
		return "none"
	}
	return conn
}

func (c *Config) validateAlerts(e *errs) {
	a := c.Alerts
	cn := c.Connections[a.Connection]
	// The destination's form is the adapter's; these are the two with a Notifier.
	switch {
	case a.Connection == "":
		if a.To() != "" {
			e.add("alerts.connection", "required with webhook or issue")
		}
	case cn == nil:
		e.add("alerts.connection", "no connection %s in connections:", a.Connection)
	case cn.Adapter == "slack":
		if a.Issue != "" || cn.Secrets[a.Webhook] == "" {
			e.add("alerts.webhook", "want one of connection %s's webhooks (%s), got %q",
				a.Connection, strings.Join(sortedKeys(cn.Secrets), ", "), a.Webhook)
		}
	case cn.Adapter == "github":
		if a.Webhook != "" || !issueRefRE.MatchString(a.Issue) {
			e.add("alerts.issue", "want owner/repo#number on connection %s, got %q", a.Connection, a.Issue)
		}
	default:
		e.add("alerts.connection", "a %s connection cannot take alerts", cn.Adapter)
	}
	if a.QuietHours != "" {
		r, err := parseTimeRange(a.QuietHours)
		e.wrap("alerts.quiet_hours", err)
		c.quiet = r
	}
}

func (c *Config) validateGrant(path, conn string, g *Grant, e *errs) {
	if g == nil {
		e.add(path, "empty grant")
		return
	}
	if !g.Subjects.IsZero() {
		// The agent's kind is known only with its file (CheckAgent), so here the
		// predicate must fit at least one kind of the connection's adapter.
		env := policy.MustEnv(policy.SubjectVars...)
		err := g.Subjects.Compile(env, true)
		if fields := c.subjectFields(conn); err == nil && len(fields) > 0 {
			for _, f := range fields {
				x := g.Subjects
				if err = x.CompileFields(env, true, f); err == nil {
					break
				}
			}
		}
		e.wrap(path+".subjects", err)
	}
	for i, r := range g.Repos {
		if !slices.Contains(c.Repos(conn), r) {
			e.add(fmt.Sprintf("%s.repos[%d]", path, i), "%q is not a repo of connection %s", r, conn)
		}
	}
	if g.Target != "" && g.Target != TargetSubject && g.Target != TargetRepo {
		e.add(path+".target", "must be subject or repo, got %q", g.Target)
	}
	// The grant's target is the default of its entries.
	for _, es := range [][]GrantEntry{g.Read, g.Act} {
		for i := range es {
			if es[i].Target == "" {
				es[i].Target = g.Target
			}
		}
	}
	actions, scopes := c.Actions(conn), c.Scopes(conn)
	for i, en := range g.Read {
		p := fmt.Sprintf("%s.read[%d]", path, i)
		a, ok := actions[en.Action]
		switch {
		case !ok:
			e.add(p, "unknown action %q", en.Action)
		case !a.Read:
			e.add(p, "%s is not a read action; grant it under act:", en.Action)
		case en.Scope != "":
			e.add(p, "reads take no scope")
		case en.Target != "" && en.Target != TargetSubject && en.Target != TargetRepo:
			e.add(p, "target must be subject or repo, got %q", en.Target)
		case slices.IndexFunc(g.Read, func(o GrantEntry) bool { return o.Action == en.Action }) != i:
			e.add(p, "%s is granted twice", en.Action)
		}
	}
	for i, en := range g.Act {
		p := fmt.Sprintf("%s.act[%d]", path, i)
		a, ok := actions[en.Action]
		switch {
		case !ok:
			e.add(p, "unknown action %q", en.Action)
		case a.Read:
			e.add(p, "%s is a read action; grant it under read:", en.Action)
		}
		if _, ok := scopes[en.Scope]; en.Scope != "" && !ok {
			e.add(p, "unknown scope %q", en.Scope)
		}
		if en.Target != "" && en.Target != TargetSubject && en.Target != TargetRepo {
			e.add(p, "target must be subject or repo, got %q", en.Target)
		}
		if slices.IndexFunc(g.Act, func(o GrantEntry) bool { return o.Action == en.Action }) != i {
			// Two entries for one action would make matching ambiguous.
			e.add(p, "%s is granted twice", en.Action)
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
