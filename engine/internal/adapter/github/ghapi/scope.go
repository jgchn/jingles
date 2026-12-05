package ghapi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"cel.dev/cel-go/common/types/ref"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/parser"

	"github.com/jgchn/jingles/engine/internal/adapter"
	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/adapter/github/mirror"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/policy"
)

// checkScope runs a grant entry's scope: its fetches in order, its lets in order,
// allow, then verify, then judge unless skip_if holds. Every error refuses, with
// the reason saying which step failed.
func (p *API) checkScope(ctx context.Context, c *call, req *Request, name string) error {
	s := c.cfg.Scopes(c.conn)[name]
	if s == nil {
		return fmt.Errorf("scope %s is not defined", name)
	}
	vars := c.vars(req, c.subject)
	for _, it := range s.Fetch {
		v, err := p.fetch(ctx, c, it.Name, &it.Value, vars)
		if err != nil {
			return fmt.Errorf("scope %s: fetch %s: %v", name, it.Name, err)
		}
		vars[it.Name] = v
	}
	for _, it := range s.Let {
		v, err := it.Value.Eval(ctx, vars)
		if err != nil {
			return fmt.Errorf("scope %s: let %s: %v", name, it.Name, err)
		}
		vars[it.Name] = v
	}
	if !s.Allow.IsZero() {
		ok, err := s.Allow.Bool(ctx, vars)
		if err != nil {
			return fmt.Errorf("scope %s: %v", name, err)
		}
		if !ok {
			return fmt.Errorf("scope %s does not allow this", name)
		}
	}
	if s.Verify != nil {
		if err := p.verify(ctx, c, s, vars, req); err != nil {
			return fmt.Errorf("scope %s: %v", name, err)
		}
	}
	if j := s.Judge; j != nil {
		if err := p.judge(ctx, c, j, vars); err != nil {
			return fmt.Errorf("scope %s: %v", name, err)
		}
	}
	return nil
}

func (p *API) judge(ctx context.Context, c *call, j *config.Judge, vars map[string]any) error {
	if !j.SkipIf.IsZero() {
		skip, err := j.SkipIf.Bool(ctx, vars)
		if err != nil {
			return fmt.Errorf("judge skip_if: %v", err)
		}
		if skip {
			return nil
		}
	}
	v, err := j.Input.Eval(ctx, vars)
	if err != nil {
		return fmt.Errorf("judge input: %v", err)
	}
	input, err := policy.Strings(v)
	if err != nil {
		return fmt.Errorf("judge input must be a list of strings: %v", err)
	}
	if p.d.Judge == nil || p.d.AgentSets == nil {
		return errors.New("no judge is configured")
	}
	set, err := p.d.AgentSets(c.run.AgentsConfigMap)
	if err != nil {
		return fmt.Errorf("agents ConfigMap %s: %v", c.run.AgentsConfigMap, err)
	}
	criteria, ok := set.Criteria(j.Criteria)
	if !ok {
		return fmt.Errorf("criteria %s is not in agents ConfigMap %s", j.Criteria, c.run.AgentsConfigMap)
	}
	yes, err := p.d.Judge.Judge(ctx, criteria, input)
	if err != nil {
		return fmt.Errorf("judge: %v", err)
	}
	if !yes {
		return fmt.Errorf("the judge (%s) said no", j.Criteria)
	}
	return nil
}

// Verify input shapes. None can start with "-", so no value turns into an option
// of the script's commands.
var shapes = map[string]*regexp.Regexp{
	"sha":   regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`),
	"int":   regexp.MustCompile(`^(?:0|[1-9][0-9]{0,18})$`),
	"login": regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`),
}

// verify passes the scope's inputs to its script. An input's value is the scope
// variable of that name (a fetch or let), else the request body's field.
func (p *API) verify(ctx context.Context, c *call, s *config.Scope, vars map[string]any, req *Request) error {
	env := map[string]string{}
	for _, name := range sortedKeys(s.Inputs) {
		var v any
		if x, ok := vars[name]; ok {
			nv, err := native(x)
			if err != nil {
				return fmt.Errorf("input %s: %v", name, err)
			}
			v = nv
		} else {
			v = req.Body[name]
		}
		str, err := scalarString(v)
		if err != nil {
			return fmt.Errorf("input %s: %v", name, err)
		}
		shape := s.Inputs[name]
		if re := shapes[shape]; re == nil || !re.MatchString(str) {
			return fmt.Errorf("input %s is not a %s", name, shape)
		}
		env[strings.ToUpper(name)] = str
	}
	if p.d.Verifier == nil {
		return errors.New("no verifier is configured")
	}
	// The script reads the mirror of the run's own repo.
	source := mirror.Dir(p.d.Config().Cluster.DataDir, ghclient.RefOf(c.run.Subject).Repo)
	ok, err := p.d.Verifier.Verify(ctx, adapter.VerifyRequest{Run: c.run, Source: source, Image: s.Verify.Image, Script: s.Verify.Script, Env: env})
	if err != nil {
		return fmt.Errorf("verify: %v", err)
	}
	if !ok {
		return errors.New("verify said no")
	}
	return nil
}

// fetch runs one fetch, re-running it while retry_while holds. A GraphQL fetch
// retries on its first page and pages through its connections once that settles.
func (p *API) fetch(ctx context.Context, c *call, name string, f *config.Fetch, vars map[string]any) (any, error) {
	var data, gv map[string]any // GraphQL: the first page, and the query's variables
	if f.GraphQL != "" {
		var err error
		if gv, err = graphQLVars(ctx, f, vars); err != nil {
			return nil, err
		}
	}
	for attempt := 0; ; attempt++ {
		var v any
		var err error
		if f.GraphQL != "" {
			if data, err = p.graphQLData(ctx, core.TokenRead, f.GraphQL, gv); err == nil {
				v = unwrap(data)
			}
		} else {
			v, err = p.fetchOnce(ctx, c, f, vars)
		}
		if err != nil {
			return nil, err
		}
		r := f.RetryWhile
		again := false
		if r != nil && attempt < r.Times {
			with := maps.Clone(vars)
			with[name] = v
			if again, err = r.Expr.Bool(ctx, with); err != nil {
				return nil, fmt.Errorf("retry_while: %v", err)
			}
		}
		if again {
			if err := p.d.Sleep(ctx, r.Every.D()); err != nil {
				return nil, err
			}
			continue
		}
		if conns := f.Paginate.Connections; len(conns) > 0 {
			if err := p.paginate(ctx, f.GraphQL, gv, data, conns); err != nil {
				return nil, err
			}
		}
		return v, nil
	}
}

func graphQLVars(ctx context.Context, f *config.Fetch, vars map[string]any) (map[string]any, error) {
	gv := map[string]any{}
	for _, k := range sortedKeys(f.Vars) {
		x := f.Vars[k]
		v, err := x.Eval(ctx, vars)
		if err != nil {
			return nil, fmt.Errorf("vars.%s: %v", k, err)
		}
		if gv[k], err = native(v); err != nil {
			return nil, fmt.Errorf("vars.%s: %v", k, err)
		}
	}
	return gv, nil
}

// unwrap reads a query of one field as that field: thread.comments, not
// thread.node.comments. The map is shared, so paging data later shows in it.
func unwrap(data map[string]any) any {
	if len(data) == 1 {
		for _, v := range data {
			return v
		}
	}
	return data
}

// fetchOnce runs a REST, audit, or snapshot fetch.
func (p *API) fetchOnce(ctx context.Context, c *call, f *config.Fetch, vars map[string]any) (any, error) {
	switch {
	case f.REST != "":
		path, err := interpolate(ctx, strings.TrimPrefix(f.REST, "GET "), vars)
		if err != nil {
			return nil, err
		}
		if f.Paginate.All {
			return p.getAll(ctx, path, maxPages)
		}
		return p.getJSON(ctx, path)
	case f.Audit != nil:
		return p.fetchAudit(ctx, c, f.Audit, vars)
	case f.Snapshot != "" && !c.own:
		return nil, fmt.Errorf("the run's subject is not on %s, so it has no %s snapshot here", c.conn, f.Snapshot)
	case f.Snapshot == config.SnapshotSubject:
		return c.subject, nil
	case f.Snapshot == config.SnapshotCI:
		var ignore []string
		if f.IgnoreChecks != "" {
			var err error
			if ignore, err = c.cfg.StringList(c.conn, f.IgnoreChecks); err != nil {
				return nil, err
			}
		}
		ci, err := p.d.Snapshots.CI(ctx, c.run.Subject, ignore)
		if err != nil {
			return nil, err
		}
		// A PR snapshot renders CI for CEL; reusing it keeps one shape for ci.
		return (&ghclient.PR{CI: ci}).CEL()["ci"], nil
	}
	return nil, errors.New("empty fetch")
}

var placeholderRE = regexp.MustCompile(`\{([^{}]*)\}`)

// interpolate fills a REST fetch's {placeholders}, each a CEL expression over the
// variables so far, escaping each value for where it lands.
func interpolate(ctx context.Context, tmpl string, vars map[string]any) (string, error) {
	env, err := policy.NewEnv(sortedKeys(vars)...)
	if err != nil {
		return "", err
	}
	qmark := strings.IndexByte(tmpl, '?')
	var out strings.Builder
	last := 0
	for _, m := range placeholderRE.FindAllStringSubmatchIndex(tmpl, -1) {
		src := tmpl[m[2]:m[3]]
		prg, err := env.Compile(src)
		if err != nil {
			return "", err
		}
		v, err := prg.Eval(ctx, vars)
		if err != nil {
			return "", err
		}
		nv, err := native(v)
		if err != nil {
			return "", err
		}
		s, err := scalarString(nv)
		if err != nil {
			return "", fmt.Errorf("{%s}: %v", src, err)
		}
		out.WriteString(tmpl[last:m[0]])
		if qmark >= 0 && m[0] > qmark {
			out.WriteString(url.QueryEscape(s))
		} else {
			out.WriteString(pathValue(s))
		}
		last = m[1]
	}
	out.WriteString(tmpl[last:])
	return out.String(), nil
}

// pathValue escapes a value for a path. Plain segments keep their slashes, so
// {subject.repo} fills owner/name; anything else, dot segments included, is
// escaped whole and stays one segment.
func pathValue(s string) string {
	if _, err := splitPath("/" + s); err == nil {
		return s
	}
	if s == "." || s == ".." {
		return strings.ReplaceAll(s, ".", "%2E")
	}
	return url.PathEscape(s)
}

// native turns a CEL value (a let's result) into plain Go; fetch results already are.
func native(v any) (any, error) {
	if rv, ok := v.(ref.Val); ok {
		return policy.Native(rv)
	}
	return v, nil
}

func scalarString(v any) (string, error) {
	switch x := v.(type) {
	case string:
		return x, nil
	case int64:
		return strconv.FormatInt(x, 10), nil
	case uint64:
		return strconv.FormatUint(x, 10), nil
	case int:
		return strconv.Itoa(x), nil
	case bool:
		return strconv.FormatBool(x), nil
	case time.Time:
		return x.UTC().Format(time.RFC3339), nil
	case nil:
		return "", errors.New("is null")
	}
	return "", fmt.Errorf("is a %T, not a string or number", v)
}

// paginate follows each listed connection's pages up to maxPages, appending their
// nodes into data. The connection is found by name in the query, and its pages are
// read by setting its after: argument.
func (p *API) paginate(ctx context.Context, query string, vars, data map[string]any, conns []string) error {
	doc, err := parser.ParseQuery(&ast.Source{Input: query})
	if err != nil || len(doc.Operations) != 1 {
		return fmt.Errorf("query does not parse: %v", err)
	}
	for _, name := range conns {
		if err := p.pageConnection(ctx, doc, vars, data, name); err != nil {
			return fmt.Errorf("paginate %s: %v", name, err)
		}
	}
	return nil
}

func (p *API) pageConnection(ctx context.Context, doc *ast.QueryDocument, vars, data map[string]any, name string) error {
	field, path := findField(doc.Operations[0].SelectionSet, name, nil)
	if field == nil {
		return errors.New("no such field in the query")
	}
	conn, err := walk(data, path)
	if err != nil {
		return err
	}
	saved := field.Arguments
	defer func() { field.Arguments = saved }()
	for page := 1; ; page++ {
		info, _ := conn["pageInfo"].(map[string]any)
		if more, _ := info["hasNextPage"].(bool); !more {
			return nil
		}
		if page >= maxPages {
			return fmt.Errorf("more than %d pages", maxPages)
		}
		cursor, _ := info["endCursor"].(string)
		if cursor == "" {
			return errors.New("hasNextPage without an endCursor")
		}
		field.Arguments = withArgument(saved, "after", &ast.Value{Kind: ast.StringValue, Raw: cursor})
		next, err := p.graphQLData(ctx, core.TokenRead, formatDocument(doc), vars)
		if err != nil {
			return err
		}
		more, err := walk(next, path)
		if err != nil {
			return err
		}
		nodes, _ := conn["nodes"].([]any)
		extra, _ := more["nodes"].([]any)
		conn["nodes"] = append(nodes, extra...)
		conn["pageInfo"] = more["pageInfo"]
	}
}

func withArgument(args ast.ArgumentList, name string, v *ast.Value) ast.ArgumentList {
	out := ast.ArgumentList{}
	for _, a := range args {
		if a.Name != name {
			out = append(out, a)
		}
	}
	return append(out, &ast.Argument{Name: name, Value: v})
}

// findField finds the first field named name and the response keys leading to it.
func findField(set ast.SelectionSet, name string, path []string) (*ast.Field, []string) {
	for _, s := range set {
		switch s := s.(type) {
		case *ast.Field:
			here := append(append([]string(nil), path...), s.Alias)
			if s.Name == name {
				return s, here
			}
			if f, p := findField(s.SelectionSet, name, here); f != nil {
				return f, p
			}
		case *ast.InlineFragment:
			if f, p := findField(s.SelectionSet, name, path); f != nil {
				return f, p
			}
		}
	}
	return nil, nil
}

// walk follows response keys through objects; a connection inside a list cannot be
// paged one cursor at a time.
func walk(v map[string]any, path []string) (map[string]any, error) {
	cur := v
	for _, k := range path {
		next, ok := cur[k].(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%s is not an object in the response", strings.Join(path, "."))
		}
		cur = next
	}
	return cur, nil
}

// fetchAudit reads the engine's audit log: the agent's successful calls of one
// action on the run's subject, newest first, optionally only those mentioning one
// of some logins. With latest it is the newest one, or null.
func (p *API) fetchAudit(ctx context.Context, c *call, a *config.AuditFetch, vars map[string]any) (any, error) {
	v, err := a.Agent.Eval(ctx, vars)
	if err != nil {
		return nil, fmt.Errorf("agent: %v", err)
	}
	agent, ok := v.Value().(string)
	if !ok {
		return nil, errors.New("agent must be a string")
	}
	var mentions []string
	if !a.Mentions.IsZero() {
		mv, err := a.Mentions.Eval(ctx, vars)
		if err != nil {
			return nil, fmt.Errorf("mentions: %v", err)
		}
		if s, ok := mv.Value().(string); ok {
			mentions = []string{s}
		} else if mentions, err = policy.Strings(mv); err != nil {
			return nil, fmt.Errorf("mentions must be a login or a list of them: %v", err)
		}
	}
	entries, err := p.d.Store.SubjectAudit(ctx, c.run.Subject, agent, a.Action)
	if err != nil {
		return nil, err
	}
	var out []any
	for _, e := range entries {
		if e.Outcome != core.AuditOK || (!a.Mentions.IsZero() && !mentionsAny(e.Body, mentions)) {
			continue
		}
		rec := auditRecord(e)
		if a.Latest {
			return rec, nil
		}
		out = append(out, rec)
	}
	if a.Latest {
		return nil, nil
	}
	if out == nil {
		out = []any{}
	}
	return out, nil
}

// auditRecord is an audit entry as a scope sees it. comment_id is GitHub's id of
// what the call created, an int when it is one, so it compares with REST ids.
func auditRecord(e *core.AuditEntry) map[string]any {
	var id any = e.ResponseID
	if n, err := strconv.ParseInt(e.ResponseID, 10, 64); err == nil {
		id = n
	}
	var body any = map[string]any{}
	if e.Body != "" {
		if v, err := core.DecodeJSON([]byte(e.Body)); err == nil {
			body = v
		}
	}
	return map[string]any{
		"run_id": e.RunID, "seq": int64(e.Seq), "action": e.Action,
		"comment_id": id, "url": e.ResponseURL,
		"created_at": e.At.UTC().Format(time.RFC3339),
		"request":    body, // the normalized body it posted, without its marker
	}
}

func mentionsAny(text string, logins []string) bool {
	for _, l := range logins {
		re := regexp.MustCompile(`(?i)(?:^|[^A-Za-z0-9_-])@` + regexp.QuoteMeta(l) + `(?:$|[^A-Za-z0-9_-])`)
		if re.MatchString(text) {
			return true
		}
	}
	return false
}
