package ghapi

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"

	"github.com/jgchn/jingles/adapterkit/core"
	"github.com/jgchn/jingles/adapterkit/rpc"
	"github.com/jgchn/jingles/adapters/github/client"
)

// Request is a call after classification: what `when:` predicates, scopes, and the
// built-ins see as request. REST and GraphQL calls take one shape: for GraphQL,
// Body is the top-level field's arguments, or its input object for a mutation,
// with every variable substituted.
type Request struct {
	Action  string
	Method  string // the HTTP method; POST for GraphQL
	Path    string // the GitHub path without its query, or /graphql
	Route   string // the matched route's path template, for REST
	Query   url.Values
	GraphQL bool
	Field   string // GraphQL: the top-level field, e.g. addReaction
	Repo    string
	Number  int            // from the path or the nodes; 0 when neither names one
	Params  map[string]any // path placeholders; number and id are ints
	Body    map[string]any
	Nodes   map[string]*Node // GraphQL: resolved node ids, by input variable
}

// Node is a resolved GraphQL node id.
type Node struct {
	ID      string
	Type    string       // __typename
	Subject ghclient.Ref // the PR or issue it belongs to; Number 0 for a repository
}

// CommitID is the commit a request binds to: REST commit_id or GraphQL commitOID.
func (r *Request) CommitID() string {
	for _, k := range []string{"commit_id", "commitOID"} {
		if s, ok := r.Body[k].(string); ok {
			return s
		}
	}
	return ""
}

// Event is a review's event (COMMENT, APPROVE, ...), or "".
func (r *Request) Event() string {
	s, _ := r.Body["event"].(string)
	return s
}

// node is the request's one node, or nil when it has none or several.
func (r *Request) node() *Node {
	if len(r.Nodes) != 1 {
		return nil
	}
	for _, n := range r.Nodes {
		return n
	}
	return nil
}

func (n *Node) cel() map[string]any {
	return map[string]any{
		"id": n.ID, "type": n.Type,
		"subject": map[string]any{"repo": n.Subject.Repo, "number": int64(n.Subject.Number)},
	}
}

// cel is the request as CEL's request variable.
func (r *Request) cel() map[string]any {
	query := map[string]any{}
	for k, v := range r.Query {
		query[k] = v[0]
	}
	nodes := map[string]any{}
	for k, n := range r.Nodes {
		nodes[k] = n.cel()
	}
	var node any
	if n := r.node(); n != nil {
		node = n.cel()
	}
	params := r.Params
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{
		"action": r.Action, "method": r.Method, "path": r.Path,
		"graphql": r.GraphQL, "field": r.Field,
		"repo": r.Repo, "number": int64(r.Number),
		"params": params, "query": query, "body": r.Body,
		"commit_id": r.CommitID(), "node": node, "nodes": nodes,
	}
}

func runCEL(r *core.Run) map[string]any {
	return map[string]any{"id": r.ID, "agent": r.Agent, "head_sha": r.Version, "pushed": r.Pushed}
}

// maxBody caps what an agent may send: reviews with many comments fit easily.
const maxBody = 1 << 20

// readObject reads a JSON object body; an empty body is an empty object.
func readObject(r *http.Request) (map[string]any, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxBody {
		return nil, fmt.Errorf("body is over %d bytes", maxBody)
	}
	if len(b) == 0 {
		return map[string]any{}, nil
	}
	v, err := rpc.DecodeJSON(b)
	if err != nil {
		return nil, errors.New("body is not JSON")
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errors.New("body must be a JSON object")
	}
	return m, nil
}

// singleQuery parses a query string, refusing repeated keys, which GitHub and a
// predicate could read differently.
func singleQuery(raw string) (url.Values, error) {
	q, err := url.ParseQuery(raw)
	if err != nil {
		return nil, errors.New("the query string does not parse")
	}
	for _, v := range q {
		if len(v) != 1 {
			return nil, errors.New("a query parameter is given more than once")
		}
	}
	return q, nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
