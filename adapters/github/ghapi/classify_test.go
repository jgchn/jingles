package ghapi

import (
	"strings"
	"testing"
)

func TestMatchTemplate(t *testing.T) {
	tests := []struct {
		tmpl, path string
		want       map[string]string
	}{
		{"/repos/{repo}/pulls/{number}", "/repos/o/r/pulls/5", map[string]string{"repo": "o/r", "number": "5"}},
		{"/repos/{repo}/pulls/{number}", "/repos/o/r/pulls/05", nil},
		{"/repos/{repo}/pulls/{number}", "/repos/o/r/pulls/x", nil},
		{"/repos/{repo}/pulls/{number}", "/repos/o/r/pulls/5/files", nil},
		{"/repos/{repo}/contents/{path}", "/repos/o/r/contents/a/b.go", map[string]string{"repo": "o/r", "path": "a/b.go"}},
		{"/repos/{repo}/commits/{ref}/check-runs", "/repos/o/r/commits/abc/check-runs", map[string]string{"repo": "o/r", "ref": "abc"}},
		{"/repos/{repo}/issues/comments/{id}/reactions", "/repos/o/r/issues/comments/9/reactions", map[string]string{"repo": "o/r", "id": "9"}},
		{"/repos/{repo}", "/repos/o", nil},
	}
	for _, tt := range tests {
		segs, err := splitPath(tt.path)
		if err != nil {
			t.Fatal(err)
		}
		got, ok := matchTemplate(tt.tmpl, segs)
		if ok != (tt.want != nil) || (ok && !equalMaps(got, tt.want)) {
			t.Errorf("matchTemplate(%q, %q) = %v, %v; want %v", tt.tmpl, tt.path, got, ok, tt.want)
		}
	}
	for _, bad := range []string{"/repos/o/r/../x", "/repos/o/r//pulls", "/repos/o/r/pulls/5%2f", "repos/o"} {
		if _, err := splitPath(bad); err == nil {
			t.Errorf("splitPath(%q) accepted", bad)
		}
	}
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestParseGraphQL(t *testing.T) {
	tests := []struct {
		name, query string
		vars        map[string]any
		err         string
		body        map[string]any
	}{
		{name: "inline literals", query: `mutation { addReaction(input: {subjectId: "IC_1", content: EYES}) { clientMutationId } }`,
			body: map[string]any{"subjectId": "IC_1", "content": "EYES"}},
		{name: "one input variable", query: `mutation($in: AddReactionInput!) { addReaction(input: $in) { clientMutationId } }`,
			vars: map[string]any{"in": map[string]any{"subjectId": "IC_1", "content": "EYES"}},
			body: map[string]any{"subjectId": "IC_1", "content": "EYES"}},
		{name: "variables inside the input", query: `mutation($id: ID!, $c: ReactionContent = EYES) { addReaction(input: {subjectId: $id, content: $c}) { clientMutationId } }`,
			vars: map[string]any{"id": "IC_1"},
			body: map[string]any{"subjectId": "IC_1", "content": "EYES"}},
		{name: "query", query: `query($id: ID!) { node(id: $id) { ... on PullRequest { title } } }`,
			vars: map[string]any{"id": "PR_1"}, body: map[string]any{"id": "PR_1"}},
		{name: "two operations", query: `query A { viewer { login } } query B { viewer { login } }`, err: "exactly one operation"},
		{name: "two fields", query: `mutation { a: addReaction(input: {}) { clientMutationId } removeReaction(input: {}) { clientMutationId } }`, err: "exactly one top-level field"},
		{name: "top alias", query: `mutation { x: addReaction(input: {subjectId: "1"}) { clientMutationId } }`, err: "aliases"},
		{name: "nested alias", query: `query { viewer { name: login } }`, err: "aliases"},
		{name: "fragment", query: `query { ...F } fragment F on Query { viewer { login } }`, err: "fragments"},
		{name: "top inline fragment", query: `query { ... on Query { viewer { login } } }`, err: "hide fields"},
		{name: "subscription", query: `subscription { x }`, err: "not allowed"},
		{name: "no input", query: `mutation { addReaction(subjectId: "1") { clientMutationId } }`, err: "input"},
		{name: "a read of another root", query: `query { viewer { login } }`, err: "starts at node or repository"},
		{name: "a read leaving its node", query: `query($id: ID!) { node(id: $id) { ... on PullRequest { repository { name } } } }`, err: "repository is not allowed"},
		{name: "garbage", query: `mutation {`, err: "does not parse"},
	}
	for _, tt := range tests {
		g, err := parseGraphQL(tt.query, tt.vars)
		if tt.err != "" {
			if err == nil || !strings.Contains(err.Error(), tt.err) {
				t.Errorf("%s: err = %v, want %q", tt.name, err, tt.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: %v", tt.name, err)
			continue
		}
		if canonical(g.body) != canonical(tt.body) {
			t.Errorf("%s: body = %v, want %v", tt.name, g.body, tt.body)
		}
	}
	g, err := parseGraphQL(`mutation { addReaction(input: {subjectId: "IC_1", content: EYES}) { clientMutationId } }`, nil)
	if err != nil {
		t.Fatal(err)
	}
	if doc := g.mutationDocument(); !strings.Contains(doc, "mutation ($input: AddReactionInput!)") ||
		!strings.Contains(doc, "addReaction(input: $input)") || !strings.Contains(doc, "reaction {") {
		t.Errorf("rewritten mutation = %s", doc)
	}
	// Every fixed result parses; mutationDocument panics on one that does not.
	for name := range mutationResults {
		g.field.Name = name
		_ = g.mutationDocument()
	}
}
