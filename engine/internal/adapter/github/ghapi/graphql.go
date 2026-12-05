package ghapi

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	// gqlparser parses GraphQL without a schema (parser.ParseQuery), which is all
	// the proxy needs: it checks a document's shape and moves its literals into
	// variables, and GitHub validates the rest. It is small, has no dependencies
	// beyond the standard library, and its formatter prints the rewritten document.
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/formatter"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vektah/gqlparser/v2/parser"
)

// maxGraphQLTokens bounds parsing work for one document.
const maxGraphQLTokens = 10_000

// gqlOp is one GraphQL request after its shape was checked.
type gqlOp struct {
	mutation  bool
	field     *ast.Field
	body      map[string]any // the field's arguments, or a mutation's input object
	inputType *ast.Type      // the input variable's type, for the rewritten mutation
	query     string         // a read's document as checked, for forwarding
	vars      map[string]any
}

// parseGraphQL checks that a document is one query or mutation with one top-level
// field, no aliases, and no fragment spreads, then resolves the field's arguments
// with vars, so predicates see the same body whether values came inline or as
// variables.
func parseGraphQL(query string, vars map[string]any) (*gqlOp, error) {
	doc, err := parser.ParseQueryWithTokenLimit(&ast.Source{Input: query}, maxGraphQLTokens)
	if err != nil {
		// The parser's message quotes the document; only its place is passed on.
		var ge *gqlerror.Error
		if errors.As(err, &ge) && len(ge.Locations) > 0 {
			return nil, fmt.Errorf("GraphQL does not parse (line %d, column %d)", ge.Locations[0].Line, ge.Locations[0].Column)
		}
		return nil, errors.New("GraphQL does not parse")
	}
	if len(doc.Fragments) > 0 {
		return nil, errors.New("GraphQL fragments are not allowed")
	}
	if len(doc.Operations) != 1 {
		return nil, fmt.Errorf("GraphQL must hold exactly one operation, not %d", len(doc.Operations))
	}
	op := doc.Operations[0]
	if op.Operation != ast.Query && op.Operation != ast.Mutation {
		return nil, fmt.Errorf("GraphQL %s operations are not allowed", op.Operation)
	}
	if len(op.Directives) > 0 {
		return nil, errors.New("GraphQL directives on the operation are not allowed")
	}
	if len(op.SelectionSet) != 1 {
		return nil, fmt.Errorf("GraphQL must select exactly one top-level field, not %d", len(op.SelectionSet))
	}
	field, ok := op.SelectionSet[0].(*ast.Field)
	if !ok {
		return nil, errors.New("a top-level GraphQL fragment can hide fields; select the field directly")
	}
	if len(field.Directives) > 0 {
		return nil, errors.New("GraphQL directives on the top-level field are not allowed")
	}
	if err := checkSelections(op.SelectionSet); err != nil {
		return nil, err
	}

	// Variables the document declares but the request leaves out take their
	// defaults; without a schema, gqlparser does not fill those in.
	all := map[string]any{}
	for _, d := range op.VariableDefinitions {
		if d.DefaultValue != nil {
			v, err := d.DefaultValue.Value(nil)
			if err != nil {
				return nil, fmt.Errorf("GraphQL variable %s's default does not resolve", d.Variable)
			}
			all[d.Variable] = v
		}
	}
	for k, v := range vars {
		all[k] = v
	}
	args := map[string]any{}
	for _, a := range field.Arguments {
		v, err := a.Value.Value(all)
		if err != nil {
			return nil, fmt.Errorf("GraphQL argument %s does not resolve", a.Name)
		}
		args[a.Name] = v
	}

	g := &gqlOp{mutation: op.Operation == ast.Mutation, field: field, body: args, vars: vars}
	if !g.mutation {
		if err := checkRead(field); err != nil {
			return nil, err
		}
		// GitHub gets the document as checked, not as sent, so no difference
		// between two parsers can widen it.
		g.query = formatDocument(doc)
		return g, nil
	}
	// GitHub's mutations take one argument, input.
	if len(field.Arguments) != 1 || field.Arguments[0].Name != "input" {
		return nil, fmt.Errorf("mutation %s must take exactly one argument, input", field.Name)
	}
	input, ok := args["input"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("mutation %s: input must be an object", field.Name)
	}
	g.body = input
	g.inputType = ast.NonNullNamedType(upperFirst(field.Name)+"Input", nil)
	if v := field.Arguments[0].Value; v.Kind == ast.Variable {
		if d := op.VariableDefinitions.ForName(v.Raw); d != nil {
			g.inputType = d.Type
		}
	}
	return g, nil
}

// checkSelections refuses aliases and fragment spreads anywhere. Inline fragments
// stay: reads need them for node(id:) { ... on PullRequest { ... } }.
func checkSelections(set ast.SelectionSet) error {
	for _, s := range set {
		switch s := s.(type) {
		case *ast.Field:
			if s.Alias != "" && s.Alias != s.Name {
				return fmt.Errorf("GraphQL aliases are not allowed (%s: %s)", s.Alias, s.Name)
			}
			if err := checkSelections(s.SelectionSet); err != nil {
				return err
			}
		case *ast.InlineFragment:
			if err := checkSelections(s.SelectionSet); err != nil {
				return err
			}
		default:
			return errors.New("GraphQL fragment spreads are not allowed")
		}
	}
	return nil
}

// readRoots are the root fields a GraphQL read may start at, with the arguments
// each takes: node is bound by its declared node id, and repository to a watched
// repo by its owner and name.
var readRoots = map[string][]string{"node": {"id"}, "repository": {"owner", "name"}}

// readFields are the fields a read may select below its root. It is an allowlist
// rather than a list of the fields that leave a node, because GitHub's schema has
// many ways out (repository, owner, an author's repositories, the timeline's cross
// references, commits, a label's issues) and grows more; a field missing here is
// refused, which fails safe. Each is a scalar, a connection that stays inside the
// PR or issue (its comments, reviews, threads), or an actor, which ends at its
// public login.
var readFields = toSet(
	"__typename", "id", "databaseId", "number", "title", "body", "bodyText", "url", "state",
	"isDraft", "merged", "mergeable", "headRefName", "headRefOid", "baseRefName", "baseRefOid",
	"createdAt", "updatedAt", "publishedAt", "submittedAt", "lastEditedAt", "closedAt", "mergedAt",
	"additions", "deletions", "changedFiles", "totalCount", "name", "login",
	"author", "editor", "resolvedBy", "assignees", "participants", "labels",
	"reviewThreads", "comments", "reviews", "pullRequestReview", "replyTo",
	"isResolved", "isOutdated", "isCollapsed", "isMinimized", "minimizedReason",
	"path", "line", "originalLine", "startLine", "originalStartLine", "diffSide", "startDiffSide",
	"subjectType", "diffHunk", "outdated", "position", "originalPosition", "viewerDidAuthor",
	"nodes", "edges", "node", "cursor", "pageInfo", "hasNextPage", "hasPreviousPage", "startCursor", "endCursor",
)

// readArgs are the arguments a field below the root may take: paging, and the
// states of a PR's reviews.
var readArgs = toSet("first", "last", "after", "before", "states")

// numbered are the fields that, directly under a repository root, name one of
// its PRs or issues by number.
var numbered = toSet("issueOrPullRequest", "issue", "pullRequest")

func toSet(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// checkRead keeps a GraphQL read on what its root is bound to (Part 4's binding):
// the root is node or repository with only its binding arguments, and every field
// below is in readFields with only readArgs, but for the one PR or issue a
// repository root names by number.
func checkRead(root *ast.Field) error {
	allowed, ok := readRoots[root.Name]
	if !ok {
		return fmt.Errorf("a GraphQL read starts at node or repository, not %s", root.Name)
	}
	for _, a := range root.Arguments {
		if !slices.Contains(allowed, a.Name) {
			return fmt.Errorf("GraphQL %s takes no argument %s here", root.Name, a.Name)
		}
	}
	return checkReadSet(root.SelectionSet, root.Name == "repository")
}

func checkReadSet(set ast.SelectionSet, underRepo bool) error {
	for _, s := range set {
		switch s := s.(type) {
		case *ast.Field:
			if len(s.Directives) > 0 {
				return errors.New("GraphQL directives are not allowed in reads")
			}
			byNumber := underRepo && numbered[s.Name]
			if !readFields[s.Name] && !byNumber {
				return fmt.Errorf("GraphQL field %s is not allowed in reads: it may leave the node the read is bound to", s.Name)
			}
			for _, a := range s.Arguments {
				if !readArgs[a.Name] && !(byNumber && a.Name == "number") {
					return fmt.Errorf("GraphQL field %s takes no argument %s in reads", s.Name, a.Name)
				}
			}
			if err := checkReadSet(s.SelectionSet, false); err != nil {
				return err
			}
		case *ast.InlineFragment:
			if len(s.Directives) > 0 {
				return errors.New("GraphQL directives are not allowed in reads")
			}
			if err := checkReadSet(s.SelectionSet, underRepo); err != nil {
				return err
			}
		}
	}
	return nil
}

// GitHub names each mutation's input type after it: addReaction takes
// AddReactionInput.
func upperFirst(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	r[0] = unicode.ToUpper(r[0])
	return string(r)
}

// mutationResults is what each mutation answers the agent with: what it made or
// changed, by id. Any other mutation answers with clientMutationId.
var mutationResults = map[string]string{
	"resolveReviewThread":             "thread { id isResolved }",
	"addPullRequestReviewThreadReply": "comment { id url }",
	"addReaction":                     "reaction { id content }",
	"markPullRequestReadyForReview":   "pullRequest { id isDraft }",
}

// mutationDocument is the mutation as forwarded: the field with the whole input in
// one variable, so the stripped and marked body is exactly what GitHub receives,
// and a fixed result. The agent's selection is dropped, since GitHub would resolve
// it with the write token, from the result out to anything that token can read.
func (g *gqlOp) mutationDocument() string {
	result, ok := mutationResults[g.field.Name]
	if !ok {
		result = "clientMutationId"
	}
	sel, err := parser.ParseQuery(&ast.Source{Input: "{ " + result + " }"})
	if err != nil {
		panic("mutationResults: " + err.Error()) // a constant; the tests parse every one
	}
	field := &ast.Field{
		Alias: g.field.Name, Name: g.field.Name,
		Arguments:    ast.ArgumentList{{Name: "input", Value: &ast.Value{Kind: ast.Variable, Raw: "input"}}},
		SelectionSet: sel.Operations[0].SelectionSet,
	}
	op := &ast.OperationDefinition{
		Operation:           ast.Mutation,
		VariableDefinitions: ast.VariableDefinitionList{{Variable: "input", Type: g.inputType}},
		SelectionSet:        ast.SelectionSet{field},
	}
	return formatDocument(&ast.QueryDocument{Operations: ast.OperationList{op}})
}

func formatDocument(doc *ast.QueryDocument) string {
	var b bytes.Buffer
	formatter.NewFormatter(&b).FormatQueryDocument(doc)
	return strings.TrimSpace(b.String())
}

// nodeQuery resolves one node id to its type and the PR, issue, or repository it
// belongs to.
const nodeQuery = `query($id: ID!) { node(id: $id) { __typename
  ... on Repository { nameWithOwner }
  ... on Issue { number repository { nameWithOwner } }
  ... on PullRequest { number repository { nameWithOwner } }
  ... on IssueComment { pullRequest { number repository { nameWithOwner } } issue { number repository { nameWithOwner } } }
  ... on PullRequestReview { pullRequest { number repository { nameWithOwner } } }
  ... on PullRequestReviewComment { pullRequest { number repository { nameWithOwner } } }
  ... on PullRequestReviewThread { pullRequest { number repository { nameWithOwner } } }
} }`

// parseNode reads nodeQuery's node.
func parseNode(id string, node map[string]any) (*Node, error) {
	typ, _ := node["__typename"].(string)
	if typ == "" {
		return nil, errors.New("it has no type")
	}
	n := &Node{ID: id, Type: typ}
	if repo, ok := node["nameWithOwner"].(string); ok {
		n.Subject.Repo = repo
		return n, nil
	}
	parent := node
	for _, k := range []string{"pullRequest", "issue"} { // a PR comment names its PR; issue is the fallback
		if p, ok := node[k].(map[string]any); ok {
			parent = p
			break
		}
	}
	num, _ := parent["number"].(int64)
	repo, _ := parent["repository"].(map[string]any)
	n.Subject.Repo, _ = repo["nameWithOwner"].(string)
	n.Subject.Number = int(num)
	if n.Subject.Repo == "" || num <= 0 {
		return nil, fmt.Errorf("it is a %s, which belongs to no PR or issue the proxy knows", typ)
	}
	return n, nil
}
