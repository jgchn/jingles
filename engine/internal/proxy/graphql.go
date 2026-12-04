package proxy

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"unicode"

	// gqlparser parses GraphQL without a schema (parser.ParseQuery), which is all
	// the proxy needs: it checks a document's shape and moves its literals into
	// variables, and GitHub validates the rest. It is small, has no dependencies
	// beyond the standard library, and its formatter prints the rewritten document.
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/formatter"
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
	query     string         // the document as sent, for reads
	vars      map[string]any
}

// parseGraphQL checks that a document is one query or mutation with one top-level
// field, no aliases, and no fragment spreads, then resolves the field's arguments
// with vars, so predicates see the same body whether values came inline or as
// variables.
func parseGraphQL(query string, vars map[string]any) (*gqlOp, error) {
	doc, err := parser.ParseQueryWithTokenLimit(&ast.Source{Input: query}, maxGraphQLTokens)
	if err != nil {
		return nil, fmt.Errorf("GraphQL does not parse: %v", err)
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
				return nil, err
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
			return nil, fmt.Errorf("GraphQL argument %s: %v", a.Name, err)
		}
		args[a.Name] = v
	}

	g := &gqlOp{mutation: op.Operation == ast.Mutation, field: field, body: args, query: query, vars: vars}
	if !g.mutation {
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
	if usesVariables(field.SelectionSet) {
		return nil, fmt.Errorf("mutation %s: its result selection may not use variables", field.Name)
	}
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

func usesVariables(set ast.SelectionSet) bool {
	for _, s := range set {
		switch s := s.(type) {
		case *ast.Field:
			for _, a := range s.Arguments {
				if hasVariable(a.Value) {
					return true
				}
			}
			if usesVariables(s.SelectionSet) {
				return true
			}
		case *ast.InlineFragment:
			if usesVariables(s.SelectionSet) {
				return true
			}
		}
	}
	return false
}

func hasVariable(v *ast.Value) bool {
	if v == nil {
		return false
	}
	if v.Kind == ast.Variable {
		return true
	}
	for _, c := range v.Children {
		if hasVariable(c.Value) {
			return true
		}
	}
	return false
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

// mutationDocument is the mutation as forwarded: the same field and result
// selection, with the whole input in one variable, so the stripped and marked body
// is exactly what GitHub receives.
func (g *gqlOp) mutationDocument() string {
	field := &ast.Field{
		Alias: g.field.Name, Name: g.field.Name,
		Arguments:    ast.ArgumentList{{Name: "input", Value: &ast.Value{Kind: ast.Variable, Raw: "input"}}},
		SelectionSet: g.field.SelectionSet,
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
		return nil, fmt.Errorf("node %s has no type", id)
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
		return nil, fmt.Errorf("node %s is a %s, which belongs to no PR or issue the proxy knows", id, typ)
	}
	return n, nil
}
