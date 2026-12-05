package config

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/policy"
)

var (
	actionNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z][a-z0-9_-]*)+$`)
	scopeNameRE  = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	agentNameRE  = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	identRE      = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	typeNameRE   = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
	placeholder  = regexp.MustCompile(`\{([^{}]*)\}`)
	bodyFieldRE  = regexp.MustCompile(`^[a-z_]+(\[\])?(\.[a-z_]+(\[\])?)*$`)
	configKeyRE  = regexp.MustCompile(`^[a-z_]+(\.[a-z_]+)*$`)
	issueRefRE   = regexp.MustCompile(`^[\w.-]+/[\w.-]+#[1-9]\d*$`)
	restMethods  = []string{"GET", "POST", "PATCH", "PUT", "DELETE"}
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
	if ok && info.Actions != nil {
		c.adapterActions(path, cn, info, e)
	} else {
		for _, an := range sortedKeys(cn.Actions) {
			c.validateAction(path+".actions."+an, an, cn.Actions[an], e)
		}
	}
	for _, sn := range sortedKeys(cn.Scopes) {
		c.validateScope(path+".scopes."+sn, name, sn, cn.Scopes[sn], e)
	}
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
			if s := c.Scopes(other)[en.Scope]; s == nil || s.Target == "" {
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
func ownTarget(a *Action) bool { return a != nil && a.Spec != nil && a.Spec.Target != "" }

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
		a := actions[en.Action]
		switch {
		case a == nil:
			e.add(p, "unknown action %q", en.Action)
		case !a.IsRead():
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
		a := actions[en.Action]
		switch {
		case a == nil:
			e.add(p, "unknown action %q", en.Action)
		case a.IsRead():
			e.add(p, "%s is a read action; grant it under read:", en.Action)
		}
		if en.Scope != "" && scopes[en.Scope] == nil {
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

// adapterActions has the adapter check the actions of a connection whose adapter
// declares its own (Info.Actions), and records each one's spec.
func (c *Config) adapterActions(path string, cn *Connection, info *adapter.Info, e *errs) {
	raw := map[string]map[string]any{}
	for an, a := range cn.Actions {
		if a != nil && (len(a.REST) > 0 || len(a.GraphQL) > 0 || a.Builtin != "" || len(a.BodyFields) > 0 ||
			len(a.RedirectHosts) > 0 || a.Token != "") {
			e.add(path+".actions."+an, "a %s action is the adapter's: it takes only the adapter's settings", cn.Adapter)
			continue
		}
		raw[an] = map[string]any{}
		if a != nil {
			raw[an] = toCEL(reflect.ValueOf(a.Settings)).(map[string]any)
		}
	}
	specs, err := info.Actions(raw, sortedKeys(cn.Secrets))
	if err != nil {
		e.add(path+".actions", "%v", err)
		return
	}
	for an, spec := range specs {
		if cn.Actions == nil {
			cn.Actions = map[string]*Action{}
		}
		if cn.Actions[an] == nil {
			cn.Actions[an] = &Action{}
		}
		cn.Actions[an].Spec = &spec
	}
}

func (c *Config) validateAction(path, name string, a *Action, e *errs) {
	if !actionNameRE.MatchString(name) {
		e.add(path, "action names are resource.action, for example pr.review")
	}
	if a != nil && len(a.Settings) > 0 {
		e.add(path, "unknown field %s", strings.Join(sortedKeys(a.Settings), ", "))
	}
	if a == nil || (len(a.REST) == 0 && len(a.GraphQL) == 0 && a.Builtin == "") {
		e.add(path, "needs rest, graphql, or builtin")
		return
	}
	env := policy.MustEnv(policy.RequestVars...)
	for i := range a.REST {
		r := &a.REST[i]
		p := fmt.Sprintf("%s.rest[%d]", path, i)
		if !slices.Contains(restMethods, r.Method) {
			e.add(p+".method", "must be one of %s", strings.Join(restMethods, ", "))
		}
		if !strings.HasPrefix(r.Path, "/") {
			e.add(p+".path", "must start with /")
		}
		for _, m := range placeholder.FindAllStringSubmatch(r.Path, -1) {
			if !identRE.MatchString(m[1]) {
				e.add(p+".path", "bad placeholder {%s}", m[1])
			}
		}
		if !r.When.IsZero() {
			e.wrap(p+".when", r.When.Compile(env, true))
		}
		for _, f := range r.Require {
			if !identRE.MatchString(f) {
				e.add(p+".require", "bad field %q", f)
			}
		}
	}
	for i := range a.GraphQL {
		g := &a.GraphQL[i]
		p := fmt.Sprintf("%s.graphql[%d]", path, i)
		if (g.Mutation == "") == (g.Query == "") {
			e.add(p, "needs exactly one of mutation or query")
		} else if !identRE.MatchString(g.Mutation + g.Query) {
			e.add(p, "bad field name %q", g.Mutation+g.Query)
		}
		if !g.When.IsZero() {
			e.wrap(p+".when", g.When.Compile(env, true))
		}
		for v, typ := range g.Node {
			if !identRE.MatchString(v) || !typeNameRE.MatchString(typ) {
				e.add(p+".node", "want variable: TypeName, got %s: %s", v, typ)
			}
		}
	}
	for _, f := range a.BodyFields {
		if !bodyFieldRE.MatchString(f) {
			e.add(path+".body_fields", "bad field %q", f)
		}
	}
	switch a.Builtin {
	case "", BuiltinReviewDelivery, BuiltinPush, BuiltinCreateRef:
	default:
		e.add(path+".builtin", "unknown built-in %q", a.Builtin)
	}
	if len(a.RedirectHosts) > 0 && !a.IsRead() {
		e.add(path+".redirect_hosts", "only read actions follow redirects")
	}
	switch {
	case a.Token == "":
	case a.Token != TokenPublic:
		e.add(path+".token", "the only token an action may name is public, got %q", a.Token)
	case !a.IsRead() || len(a.GraphQL) > 0:
		e.add(path+".token", "only REST reads may use the public token")
	default:
		for i, r := range a.REST {
			if !strings.HasPrefix(r.Path, "/repos/{repo}") {
				e.add(fmt.Sprintf("%s.rest[%d].path", path, i), "a public read names its repo: /repos/{repo}...")
			}
		}
	}
}

func (c *Config) validateScope(path, conn, name string, s *Scope, e *errs) {
	if !scopeNameRE.MatchString(name) {
		e.add(path, "scope names are lowercase words joined by -")
	}
	if s == nil || (s.Allow.IsZero() && s.Verify == nil) {
		e.add(path, "needs allow or verify")
		return
	}
	// Each fetch and let sees the engine's variables and the names before it.
	vars := slices.Clone(policy.RequestVars)
	declare := func(p, n string) {
		if !identRE.MatchString(n) || policy.IsBuiltinVar(n) || slices.Contains(vars, n) {
			e.add(p, "%q cannot be a variable name here", n)
			return
		}
		vars = append(vars, n)
	}
	for i := range s.Fetch {
		it := &s.Fetch[i]
		p := path + ".fetch." + it.Name
		c.validateFetch(p, conn, it.Name, &it.Value, vars, e)
		declare(p, it.Name)
	}
	for i := range s.Let {
		it := &s.Let[i]
		p := path + ".let." + it.Name
		e.wrap(p, it.Value.Compile(policy.MustEnv(vars...), false))
		declare(p, it.Name)
	}
	env := policy.MustEnv(vars...)
	if !s.Allow.IsZero() {
		e.wrap(path+".allow", s.Allow.Compile(env, true))
	}
	if j := s.Judge; j != nil {
		if s.Allow.IsZero() {
			e.add(path+".judge", "a judge only narrows allow, which is missing")
		}
		if !strings.HasSuffix(j.Criteria, ".md") || strings.Contains(j.Criteria, "/") {
			e.add(path+".judge.criteria", "want a criteria file name like consent-criteria.md")
		}
		if j.Input.IsZero() {
			e.add(path+".judge.input", "required")
		} else {
			e.wrap(path+".judge.input", j.Input.Compile(env, false))
		}
		if !j.SkipIf.IsZero() {
			e.wrap(path+".judge.skip_if", j.SkipIf.Compile(env, true))
		}
	}
	for in, shape := range s.Inputs {
		if !identRE.MatchString(in) {
			e.add(path+".inputs", "bad input name %q", in)
		}
		if !InputShapes[shape] {
			e.add(path+".inputs."+in, "shape must be sha, int, or login, got %q", shape)
		}
	}
	if s.Target != "" && s.Target != TargetRepo {
		e.add(path+".target", "must be repo, got %q", s.Target)
	}
	if v := s.Verify; v != nil {
		if c.Images[v.Image] == "" {
			e.add(path+".verify.image", "%q is not a key of images", v.Image)
		}
		if strings.TrimSpace(v.Script) == "" {
			e.add(path+".verify.script", "required")
		}
	}
}

func (c *Config) validateFetch(path, conn, name string, f *Fetch, vars []string, e *errs) {
	kinds := 0
	for _, set := range []bool{f.GraphQL != "", f.REST != "", f.Audit != nil, f.Snapshot != ""} {
		if set {
			kinds++
		}
	}
	if kinds != 1 {
		e.add(path, "needs exactly one of graphql, rest, audit, or snapshot")
		return
	}
	env := policy.MustEnv(vars...)
	for v, x := range f.Vars {
		e.wrap(path+".vars."+v, x.Compile(env, false))
		f.Vars[v] = x
	}
	switch {
	case f.GraphQL != "":
		if f.Paginate.All {
			e.add(path+".paginate", "a GraphQL fetch lists the connections to page through")
		}
	case f.REST != "":
		method, rest, _ := strings.Cut(f.REST, " ")
		if method != "GET" || !strings.HasPrefix(rest, "/") {
			e.add(path+".rest", `want "GET /path", got %q`, f.REST)
		}
		for _, m := range placeholder.FindAllStringSubmatch(rest, -1) {
			if _, err := env.Compile(m[1]); err != nil {
				e.wrap(path+".rest", err)
			}
		}
		if len(f.Paginate.Connections) > 0 {
			e.add(path+".paginate", "a REST fetch paginates with true")
		}
		if len(f.Vars) > 0 {
			e.add(path+".vars", "REST fetches take values in {placeholders}")
		}
	case f.Audit != nil:
		a := f.Audit
		if a.Agent.IsZero() {
			e.add(path+".audit.agent", "required")
		} else {
			e.wrap(path+".audit.agent", a.Agent.Compile(env, false))
		}
		if c.Actions(conn)[a.Action] == nil {
			e.add(path+".audit.action", "unknown action %q", a.Action)
		}
		if !a.Mentions.IsZero() {
			e.wrap(path+".audit.mentions", a.Mentions.Compile(env, false))
		}
	case f.Snapshot != "":
		if f.Snapshot != SnapshotCI && f.Snapshot != SnapshotSubject {
			e.add(path+".snapshot", "must be ci or subject, got %q", f.Snapshot)
		}
	}
	if f.IgnoreChecks != "" {
		if f.Snapshot != SnapshotCI {
			e.add(path+".ignore_checks", "only a ci snapshot ignores checks")
		} else if _, err := c.StringList(conn, f.IgnoreChecks); err != nil {
			e.wrap(path+".ignore_checks", err)
		}
	}
	if (f.Paginate.All || len(f.Paginate.Connections) > 0) && (f.Audit != nil || f.Snapshot != "") {
		e.add(path+".paginate", "only GraphQL and REST fetches paginate")
	}
	if r := f.RetryWhile; r != nil {
		// The condition reads the fetch's own result.
		e.wrap(path+".retry_while.expr", r.Expr.Compile(policy.MustEnv(append(slices.Clone(vars), name)...), true))
		if r.Times < 1 || r.Times > 10 {
			e.add(path+".retry_while.times", "must be 1 to 10")
		}
		if r.Every.D() <= 0 {
			e.add(path+".retry_while.every", "must be positive")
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
