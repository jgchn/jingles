package ghapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/jgchn/jingles/engine/internal/adapter/github/client"
	"github.com/jgchn/jingles/engine/internal/config"
	"github.com/jgchn/jingles/engine/internal/core"
	"github.com/jgchn/jingles/engine/internal/policy"
)

var (
	// Only plain segments pass, so no encoding, dot segment, or empty segment can
	// make the path GitHub sees differ from the one matched (gh_get.py's _NAME).
	segmentRE  = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	positiveRE = regexp.MustCompile(`^[1-9][0-9]{0,18}$`)
)

func splitPath(p string) ([]string, error) {
	if !strings.HasPrefix(p, "/") {
		return nil, errors.New("the path must start with /")
	}
	segs := strings.Split(p[1:], "/")
	for _, s := range segs {
		if s == "." || s == ".." || !segmentRE.MatchString(s) {
			return nil, errors.New("the path has a segment the proxy does not pass on")
		}
	}
	return segs, nil
}

// matchTemplate matches path segments against a route template. {repo} takes two
// segments (owner/name), a final {path} takes the rest, {number} and {id} must be
// positive integers, and any other placeholder takes one segment.
func matchTemplate(tmpl string, segs []string) (map[string]string, bool) {
	parts := strings.Split(strings.TrimPrefix(tmpl, "/"), "/")
	params := map[string]string{}
	i := 0
	for j, part := range parts {
		name, ok := strings.CutPrefix(part, "{")
		name, ok2 := strings.CutSuffix(name, "}")
		switch {
		case !ok || !ok2:
			if i >= len(segs) || segs[i] != part {
				return nil, false
			}
			i++
		case name == "repo":
			if i+2 > len(segs) {
				return nil, false
			}
			params[name] = segs[i] + "/" + segs[i+1]
			i += 2
		case name == "path" && j == len(parts)-1:
			if i >= len(segs) {
				return nil, false
			}
			params[name] = strings.Join(segs[i:], "/")
			i = len(segs)
		default:
			if i >= len(segs) || ((name == "number" || name == "id") && !positiveRE.MatchString(segs[i])) {
				return nil, false
			}
			params[name] = segs[i]
			i++
		}
	}
	return params, i == len(segs)
}

func celParams(params map[string]string) map[string]any {
	out := map[string]any{}
	for k, v := range params {
		if k == "number" || k == "id" {
			n, _ := strconv.ParseInt(v, 10, 64)
			out[k] = n
		} else {
			out[k] = v
		}
	}
	return out
}

// classifyREST finds the one action a REST call is: by method, path template,
// when: over the body, and require: fields.
func (p *API) classifyREST(ctx context.Context, c *call, r *http.Request) (*Request, *refusal) {
	if r.URL.RawPath != "" {
		return nil, deny("encoded characters are not allowed in paths")
	}
	ghPath := r.URL.Path
	segs, err := splitPath(ghPath)
	if err != nil {
		return nil, deny("%v", err)
	}
	query, err := singleQuery(r.URL.RawQuery)
	if err != nil {
		return nil, deny("%v", err)
	}
	// GitHub reads parameters from a write's query string too, where no
	// predicate or scope looks.
	if r.Method != http.MethodGet && r.URL.RawQuery != "" {
		return nil, deny("a %s takes no query string; send its parameters in the body", r.Method)
	}
	body, err := readObject(r)
	if err != nil {
		return nil, deny("%v", err)
	}
	if r.Method == http.MethodGet && len(body) > 0 {
		return nil, deny("a GET takes no body")
	}
	var cands []*Request
	var elsewhere string // a repo that only an action of another run's repo matched
	for _, name := range sortedKeys(c.cfg.Actions(c.conn)) {
		a := c.cfg.Actions(c.conn)[name]
		for i := range a.REST {
			rt := &a.REST[i]
			if rt.Method != r.Method {
				continue
			}
			params, ok := matchTemplate(rt.Path, segs)
			if !ok {
				continue
			}
			req := &Request{
				Action: name, Method: r.Method, Path: ghPath, Route: rt.Path, Query: query,
				Repo: params["repo"], Params: celParams(params), Body: body,
			}
			if n, ok := params["number"]; ok {
				req.Number, _ = strconv.Atoi(n)
			}
			if req.Repo == "" && strings.HasPrefix(rt.Path, "/search/") {
				if req.Repo, err = searchRepo(query.Get("q")); err != nil {
					return nil, deny("%v", err)
				}
			}
			// A public read reaches only repos outside the watched ones; every other
			// action only the run's repo.
			if a.Token == config.TokenPublic {
				if watched(c.cfg.Repos(c.conn), req.Repo) {
					continue
				}
			} else if c.own && req.Repo != "" && !strings.EqualFold(req.Repo, ghclient.RefOf(c.run.Subject).Repo) {
				elsewhere = req.Repo
				continue
			}
			ok, ref := p.routeHolds(ctx, c, req, rt.When, rt.Require)
			if ref != nil {
				return nil, ref
			}
			if ok {
				cands = append(cands, req)
				break // one route is enough to make it this action
			}
		}
	}
	if len(cands) == 0 && elsewhere != "" {
		return nil, deny("the path names a repo that is not this run's repo, %s", ghclient.RefOf(c.run.Subject).Repo)
	}
	return pick(cands, "this "+r.Method)
}

var (
	// Any of these words before a colon counts as a qualifier, even inside another
	// word: refusing too much is safe, and GitHub's parsing is not documented. A
	// leading - or NOT negates it, so it is captured to be refused.
	qualifierRE = regexp.MustCompile(`(?i)(-|\bnot\s+)?(repo|org|user|owner)\s*:\s*"?([^\s"]*)`)
	repoNameRE  = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)
)

// searchRepo is the one repo a search's q names with repo:, which binds it as a
// path's {repo} binds any other read. Without it, a search would reach every repo
// the token can read; org:, user:, and owner: would widen it again.
func searchRepo(q string) (string, error) {
	var repo string
	for _, m := range qualifierRE.FindAllStringSubmatch(q, -1) {
		switch {
		case m[1] != "":
			return "", fmt.Errorf("a search may not exclude with -%s: or NOT %s:", strings.ToLower(m[2]), strings.ToLower(m[2]))
		case !strings.EqualFold(m[2], "repo"):
			return "", fmt.Errorf("a search may not use %s: qualifiers; name its repo with repo:", strings.ToLower(m[2]))
		case !repoNameRE.MatchString(m[3]):
			return "", errors.New("a search's repo: qualifier must be owner/name")
		case repo != "" && !strings.EqualFold(repo, m[3]):
			return "", errors.New("a search names one repo")
		}
		repo = m[3]
	}
	if repo == "" {
		return "", errors.New("a search must name its repo with a repo: qualifier")
	}
	return repo, nil
}

// watched reports whether repo is one of the connection's repos; GitHub ignores case.
func watched(repos []string, repo string) bool {
	for _, r := range repos {
		if strings.EqualFold(r, repo) {
			return true
		}
	}
	return false
}

// classifyGraphQL finds the one action a GraphQL call is: by operation and field,
// the declared node ids' types, and when: over the normalized body.
func (p *API) classifyGraphQL(ctx context.Context, c *call, r *http.Request) (*Request, *gqlOp, *refusal) {
	doc, err := readObject(r)
	if err != nil {
		return nil, nil, deny("%v", err)
	}
	for k := range doc {
		if k != "query" && k != "variables" && k != "operationName" {
			return nil, nil, deny("a GraphQL request takes only query, variables, and operationName")
		}
	}
	q, _ := doc["query"].(string)
	vars, ok := doc["variables"].(map[string]any)
	if doc["variables"] != nil && !ok {
		return nil, nil, deny("GraphQL variables must be an object")
	}
	g, err := parseGraphQL(q, vars)
	if err != nil {
		return nil, nil, deny("%v", err)
	}
	// A repository root names its repo, which read binds to the watched repos.
	var repoRoot string
	if !g.mutation && g.field.Name == "repository" {
		owner, _ := g.body["owner"].(string)
		name, _ := g.body["name"].(string)
		if repoRoot = owner + "/" + name; !repoNameRE.MatchString(repoRoot) {
			return nil, nil, deny("GraphQL repository needs its owner and name")
		}
	}
	var cands []*Request
	for _, name := range sortedKeys(c.cfg.Actions(c.conn)) {
		a := c.cfg.Actions(c.conn)[name]
		for i := range a.GraphQL {
			rt := &a.GraphQL[i]
			if (g.mutation && rt.Mutation != g.field.Name) || (!g.mutation && rt.Query != g.field.Name) {
				continue
			}
			nodes, ok, ref := p.resolveNodes(ctx, c, rt.Node, g.body)
			if ref != nil {
				return nil, nil, ref
			}
			if !ok {
				continue
			}
			req := &Request{
				Action: name, Method: http.MethodPost, Path: graphQLPath,
				GraphQL: true, Field: g.field.Name, Body: g.body, Nodes: nodes, Repo: repoRoot,
			}
			for _, v := range sortedKeys(nodes) {
				n := nodes[v]
				if c.own && !strings.EqualFold(n.Subject.Repo, ghclient.RefOf(c.run.Subject).Repo) {
					return nil, nil, deny("the node in %s belongs to %s, not this run's repo, %s", v, n.Subject.Repo, ghclient.RefOf(c.run.Subject).Repo)
				}
				if req.Repo == "" {
					req.Repo, req.Number = n.Subject.Repo, n.Subject.Number
				}
			}
			ok, ref = p.routeHolds(ctx, c, req, rt.When, nil)
			if ref != nil {
				return nil, nil, ref
			}
			if ok {
				cands = append(cands, req)
				break
			}
		}
	}
	kind := "query"
	if g.mutation {
		kind = "mutation"
	}
	req, ref := pick(cands, "GraphQL "+kind+" "+g.field.Name)
	return req, g, ref
}

func pick(cands []*Request, what string) (*Request, *refusal) {
	switch len(cands) {
	case 0:
		return nil, deny("%s is no action in the vocabulary", what)
	case 1:
		return cands[0], nil
	}
	names := make([]string, len(cands))
	for i, c := range cands {
		names[i] = c.Action
	}
	return nil, deny("%s matches several actions (%s); refused as ambiguous", what, strings.Join(names, ", "))
}

// routeHolds evaluates a route's when: and require:. A when: that errors (a
// missing field, say) does not hold. Its subject is the request's target, which is
// the run's subject unless the path names another number in the repo.
func (p *API) routeHolds(ctx context.Context, c *call, req *Request, when policy.Expr, require []string) (bool, *refusal) {
	for _, f := range require {
		if v, ok := req.Body[f]; !ok || v == nil {
			return false, nil
		}
	}
	if when.IsZero() {
		return true, nil
	}
	subject, ref := p.targetSubject(ctx, c, req.Repo, req.Number)
	if ref != nil {
		return false, ref
	}
	ok, _ := when.Bool(ctx, c.vars(req, subject))
	return ok, nil
}

// targetSubject is what when: sees as subject. A number other than the run's is
// refused right away unless some grant entry may reach the whole repo; then its
// kind is read from GitHub, so an issue comment on a PR number is still a PR
// action. Another repo (a public read) has no subject.
func (p *API) targetSubject(ctx context.Context, c *call, repo string, number int) (map[string]any, *refusal) {
	switch {
	case !c.own:
		// No subject here: only a number in the connection's repos has one.
		if number == 0 || !c.inRepos(repo) {
			return nil, nil
		}
	case !strings.EqualFold(repo, ghclient.RefOf(c.run.Subject).Repo) && repo != "":
		return nil, nil
	case number == 0 || number == ghclient.RefOf(c.run.Subject).Number:
		return c.subject, nil
	}
	if s, ok := c.targets[number]; ok {
		return s, nil
	}
	if !c.repoWide() {
		return nil, deny("#%d is not this run's subject, %s", number, c.run.Subject)
	}
	v, err := p.getJSON(ctx, fmt.Sprintf("/repos/%s/issues/%d", repo, number))
	if err != nil {
		return nil, deny("cannot read %s#%d: %v", repo, number, err)
	}
	m, _ := v.(map[string]any)
	kind := core.KindIssue
	if m["pull_request"] != nil {
		kind = core.KindPR
	}
	user, _ := m["user"].(map[string]any)
	s := map[string]any{
		"kind": string(kind), "repo": repo, "number": int64(number),
		"author": user["login"], "state": m["state"],
	}
	c.targets[number] = s
	return s, nil
}

// resolveNodes resolves the node ids a route declares. ok is false when one is
// missing or of another type, so the route does not match.
func (p *API) resolveNodes(ctx context.Context, c *call, decl map[string]string, body map[string]any) (map[string]*Node, bool, *refusal) {
	nodes := map[string]*Node{}
	for _, v := range sortedKeys(decl) {
		id, _ := body[v].(string)
		if id == "" {
			return nil, false, nil
		}
		n, ok := c.nodes[id]
		if !ok {
			data, err := p.graphQLData(ctx, core.TokenRead, nodeQuery, map[string]any{"id": id})
			if err != nil {
				// GitHub's message quotes the id, which the agent chose.
				return nil, false, deny("cannot resolve the node in %s", v)
			}
			m, _ := data["node"].(map[string]any)
			if m == nil {
				return nil, false, deny("the node in %s does not exist", v)
			}
			if n, err = parseNode(id, m); err != nil {
				return nil, false, deny("the node in %s: %v", v, err)
			}
			c.nodes[id] = n
		}
		if n.Type != decl[v] {
			return nil, false, nil
		}
		nodes[v] = n
	}
	return nodes, true, nil
}

// vars are the CEL variables for request predicates and scopes.
func (c *call) vars(req *Request, subject map[string]any) map[string]any {
	return map[string]any{
		policy.VarRequest: req.cel(),
		policy.VarSubject: subject,
		policy.VarRun:     runCEL(c.run),
		policy.VarMe:      c.cfg.Owner,
		policy.VarConfig:  c.cfg.Values(c.conn),
	}
}
