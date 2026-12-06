package ghconf

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/yamlutil"
)

// base is a connection's actions: and scopes: that check.
const base = `
actions:
  pr.read: { rest: [{ method: GET, path: "/repos/{repo}/pulls/{number}" }] }
  pr.comment: { rest: [{ method: POST, path: "/repos/{repo}/issues/{number}/comments" }], body_fields: [body] }
  pr.push: { builtin: push }
  public.read: { token: public, rest: [{ method: GET, path: "/repos/{repo}/issues/{number}" }] }
scopes:
  own: { allow: "true" }
  filed: { allow: "true", target: repo }
  green: { fetch: { ci: { snapshot: ci, ignore_checks: review.ignore_checks, retry_while: { expr: "ci.state == 'pending'", times: 2, every: 1s } } }, let: { ok: "ci.state == 'success'" }, allow: ok }
`

// definitions are y's actions and scopes as the core passes them.
func definitions(t *testing.T, y string) adapter.Definitions {
	t.Helper()
	var doc map[string]yaml.Node
	if err := yaml.Unmarshal([]byte(y), &doc); err != nil {
		t.Fatal(err)
	}
	d := adapter.Definitions{
		Secrets: []string{"write"}, Images: []string{"agent", "sandbox"},
		Values: map[string]any{
			"review": map[string]any{"approve": true, "ignore_checks": []any{"codecov/patch"}},
			"limits": map[string]any{"stale_after": 48 * time.Hour},
		},
	}
	for key, out := range map[string]*map[string]json.RawMessage{"actions": &d.Actions, "scopes": &d.Scopes} {
		n := doc[key]
		*out = map[string]json.RawMessage{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			js, err := yamlutil.JSON(n.Content[i+1])
			if err != nil {
				t.Fatal(err)
			}
			(*out)[n.Content[i].Value] = js
		}
	}
	return d
}

func TestBaseChecks(t *testing.T) {
	v, err := Check(definitions(t, base))
	if err != nil {
		t.Fatal(err)
	}
	if !v.Actions["pr.read"].Read || v.Actions["pr.comment"].Read || v.Actions["pr.push"].Read {
		t.Errorf("reads: %+v", v.Actions)
	}
	if v.Actions["public.read"].Reach == "" || v.Actions["pr.read"].Reach != "" {
		t.Errorf("a public read's reach: %+v", v.Actions)
	}
	if v.Scopes["filed"].Target != adapter.TargetRepo || v.Scopes["own"].Target != "" {
		t.Errorf("scope targets: %+v", v.Scopes)
	}
	voc, err := Parse(adapter.Connection{Actions: definitions(t, base).Actions, Scopes: definitions(t, base).Scopes, Values: definitions(t, base).Values})
	if err != nil {
		t.Fatal(err)
	}
	green := voc.Scopes["green"]
	if names := green.Fetch.Names(); len(names) != 1 || green.Fetch[0].Value.RetryWhile.Every.D() != time.Second || green.Allow.Program() == nil {
		t.Errorf("green: %+v", green)
	}
	if name, n := voc.Builtin(BuiltinPush); name != "pr.push" || n != 1 {
		t.Errorf("Builtin(push) = %s, %d", name, n)
	}
}

// Each problem is reported with its path under the connection, as config.yaml
// leads it with connections.<name>.
func TestInvalid(t *testing.T) {
	// Each case adds one entry to base's actions: or scopes:.
	tests := []struct {
		name, action, scope, want string
	}{
		{name: "unknown action field", action: "pr.x: { builtin: push, webhook: a }", want: "field webhook not found"},
		{name: "action without routes", action: "issue.close: {}", want: "needs rest, graphql, or builtin"},
		{name: "bad method", action: "pr.x: { rest: [{ method: FETCH, path: /a }] }", want: "method"},
		{name: "bad path", action: "pr.x: { rest: [{ method: POST, path: a }] }", want: "must start with /"},
		{name: "when compile error", action: "pr.x: { rest: [{ method: POST, path: /a, when: 'request.body.event ==' }] }", want: "actions.pr.x.rest[0].when"},
		{name: "graphql needs one field", action: "pr.x: { graphql: [{ mutation: a, query: b }] }", want: "exactly one of mutation or query"},
		{name: "bad node type", action: "pr.x: { graphql: [{ mutation: a, node: { id: thread } }] }", want: "TypeName"},
		{name: "unknown builtin", action: "pr.x: { builtin: merge }", want: "unknown built-in"},
		{name: "public write", action: "pr.x: { token: public, rest: [{ method: POST, path: '/repos/{repo}/x' }] }", want: "only REST reads"},
		{name: "public GraphQL read", action: "pr.x: { token: public, graphql: [{ query: node }] }", want: "only REST reads"},
		{name: "public read with no repo", action: "pr.x: { token: public, rest: [{ method: GET, path: /search/issues }] }", want: "names its repo"},
		{name: "write token named", action: "pr.x: { token: write, rest: [{ method: GET, path: '/repos/{repo}' }] }", want: "only token"},
		{name: "bad action name", action: "comment: { builtin: push }", want: "resource.action"},
		{name: "redirects on a write", action: "pr.x: { rest: [{ method: POST, path: /a }], redirect_hosts: [h] }", want: "only read actions"},
		{name: "an unknown redirect body", action: "pr.x: { rest: [{ method: GET, path: /a }], redirect_hosts: [h], redirect_body: some }", want: "tail or whole"},
		{name: "a redirect body without hosts", action: "pr.x: { rest: [{ method: GET, path: /a }], redirect_body: whole }", want: "needs redirect_hosts"},
		{name: "no allow or verify", scope: "s: { fetch: { a: { snapshot: ci } } }", want: "needs allow or verify"},
		{name: "allow compile error", scope: "s: { allow: 'request.body.x &&' }", want: "scopes.s.allow"},
		{name: "let before its dependency", scope: "s: { let: { b: 'a + 1', a: '1' }, allow: 'b > 1' }", want: "undeclared reference to 'a'"},
		{name: "let shadows a variable", scope: "s: { let: { request: '1' }, allow: 'true' }", want: "cannot be a variable name"},
		{name: "fetch uses a later fetch", scope: "s: { fetch: { x: { rest: 'GET /a/{y.id}' }, y: { snapshot: ci } }, allow: 'true' }", want: "undeclared reference to 'y'"},
		{name: "fetch with two kinds", scope: "s: { fetch: { x: { rest: 'GET /a', snapshot: ci } }, allow: 'true' }", want: "exactly one of"},
		{name: "rest not GET", scope: "s: { fetch: { x: { rest: 'POST /a' } }, allow: 'true' }", want: "GET /path"},
		{name: "bad snapshot", scope: "s: { fetch: { x: { snapshot: pr } }, allow: 'true' }", want: "must be ci or subject"},
		{name: "ignore_checks not a list", scope: "s: { fetch: { x: { snapshot: ci, ignore_checks: review.approve } }, allow: 'true' }", want: "not a list"},
		{name: "ignore_checks missing", scope: "s: { fetch: { x: { snapshot: ci, ignore_checks: review.nope } }, allow: 'true' }", want: "not a list"},
		{name: "graphql paginate true", scope: "s: { fetch: { x: { graphql: 'query{a}', paginate: true } }, allow: 'true' }", want: "lists the connections"},
		{name: "retry times", scope: "s: { fetch: { x: { graphql: 'query{a}', retry_while: { expr: 'x.a', times: 50, every: 1s } } }, allow: 'true' }", want: "1 to 10"},
		{name: "retry expr compile", scope: "s: { fetch: { x: { graphql: 'query{a}', retry_while: { expr: 'x.a ==', times: 1, every: 1s } } }, allow: 'true' }", want: "retry_while.expr"},
		{name: "audit unknown action", scope: "s: { fetch: { x: { audit: { agent: run.agent, action: pr.nope } } }, allow: 'true' }", want: "unknown action"},
		{name: "verify image unknown", scope: "s: { verify: { image: gpu, script: 'true' } }", want: "not a key of images"},
		{name: "bad input shape", scope: "s: { inputs: { base: path }, verify: { image: sandbox, script: 'true' } }", want: "shape must be"},
		{name: "judge without allow", scope: "s: { judge: { criteria: c.md, input: '[]' }, verify: { image: sandbox, script: 'true' } }", want: "judge only narrows allow"},
		{name: "judge criteria path", scope: "s: { allow: 'true', judge: { criteria: ../x.md, input: '[]' } }", want: "criteria file name"},
		{name: "unknown scope key", scope: "s: { allow: 'true', deny: 'false' }", want: "field deny not found"},
		{name: "bad scope name", scope: "Own: { allow: 'true' }", want: "scope names"},
		{name: "fetches keep their order", scope: "s: { fetch: { b: { rest: 'GET /a/{a.id}' }, a: { snapshot: ci } }, allow: 'true' }", want: "scopes.s.fetch.b.rest"},
		{name: "a decoding error has its path", scope: "s: { allow: 'true', fetch: [] }", want: "scopes.s: "},
	}
	for _, tt := range tests {
		y := base
		if tt.action != "" {
			y = strings.Replace(y, "actions:\n", "actions:\n  "+tt.action+"\n", 1)
		}
		if tt.scope != "" {
			y = strings.Replace(y, "scopes:\n", "scopes:\n  "+tt.scope+"\n", 1)
		}
		_, err := Check(definitions(t, y))
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: err = %v, want it to mention %q", tt.name, err, tt.want)
		}
	}
}

// Every problem comes back, each its own error of the joined one.
func TestAllProblemsReported(t *testing.T) {
	y := strings.Replace(base, "actions:\n", "actions:\n  pr.x: { builtin: merge }\n  pr.y: {}\n", 1)
	_, err := Check(definitions(t, y))
	j, ok := err.(interface{ Unwrap() []error })
	if !ok || len(j.Unwrap()) != 2 {
		t.Fatalf("want two errors, got %v", err)
	}
	for _, e := range j.Unwrap() {
		if !strings.HasPrefix(e.Error(), "actions.pr.") {
			t.Errorf("%q does not lead with its path", e)
		}
	}
}
