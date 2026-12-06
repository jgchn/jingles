package ghconf

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/policy"
)

var (
	actionNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]*(\.[a-z][a-z0-9_-]*)+$`)
	scopeNameRE  = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
	identRE      = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
	typeNameRE   = regexp.MustCompile(`^[A-Z][A-Za-z0-9]*$`)
	placeholder  = regexp.MustCompile(`\{([^{}]*)\}`)
	bodyFieldRE  = regexp.MustCompile(`^[a-z_]+(\[\])?(\.[a-z_]+(\[\])?)*$`)
	restMethods  = []string{"GET", "POST", "PATCH", "PUT", "DELETE"}
)

func validateAction(path, name string, a *Action, e *errs) {
	if !actionNameRE.MatchString(name) {
		e.add(path, "action names are resource.action, for example pr.review")
	}
	if len(a.REST) == 0 && len(a.GraphQL) == 0 && a.Builtin == "" {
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
	case a.RedirectBody != "" && a.RedirectBody != RedirectTail && a.RedirectBody != RedirectWhole:
		e.add(path+".redirect_body", "redirect_body is tail or whole, got %q", a.RedirectBody)
	case a.RedirectBody != "" && len(a.RedirectHosts) == 0:
		e.add(path+".redirect_body", "redirect_body needs redirect_hosts")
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

// validateScope checks and compiles s; its audit fetches name v's actions, all
// of which are parsed by now. images says whether verify's image is checked
// against d.Images.
func (v *Vocabulary) validateScope(path, name string, s *Scope, d adapter.Definitions, images bool, e *errs) {
	if !scopeNameRE.MatchString(name) {
		e.add(path, "scope names are lowercase words joined by -")
	}
	if s.Allow.IsZero() && s.Verify == nil {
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
		v.validateFetch(p, it.Name, &it.Value, vars, d.Values, e)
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
	if s.Target != "" && s.Target != adapter.TargetRepo {
		e.add(path+".target", "must be repo, got %q", s.Target)
	}
	if vf := s.Verify; vf != nil {
		if images && !slices.Contains(d.Images, vf.Image) {
			e.add(path+".verify.image", "%q is not a key of images", vf.Image)
		}
		if strings.TrimSpace(vf.Script) == "" {
			e.add(path+".verify.script", "required")
		}
	}
}

func (v *Vocabulary) validateFetch(path, name string, f *Fetch, vars []string, values map[string]any, e *errs) {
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
	for n, x := range f.Vars {
		e.wrap(path+".vars."+n, x.Compile(env, false))
		f.Vars[n] = x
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
		if v.Actions[a.Action] == nil {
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
		} else if _, err := policy.StringList(values, f.IgnoreChecks); err != nil {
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
