package policy

import (
	"fmt"
	"strings"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/operators"
	"cel.dev/cel-go/common/types"

	"github.com/jgchn/jingles/engine/internal/adapter"
)

// checkFields validates, against each variable's schema, every field selection
// and index rooted at one of the variables in fields, so a trigger on a field the
// kind lacks fails when its agent file loads instead of evaluating to an error
// on every cycle.
//
// It walks the checked AST rather than declaring the variables as CEL object
// types: object types need proto messages or a custom types.Provider whose field
// getters would have to read the plain maps snapshots evaluate over, which
// changes how every expression runs. The walk changes nothing at run time (the
// variables stay dyn), and only rejects paths that could never resolve.
func checkFields(checked *cel.Ast, fields map[string]adapter.Type) error {
	if len(fields) == 0 {
		return nil
	}
	nav := ast.NavigateAST(checked.NativeRep())
	for _, e := range ast.MatchDescendants(nav, isAccess) {
		if _, _, _, err := resolve(e, fields); err != nil {
			return err
		}
	}
	return nil
}

func isAccess(e ast.NavigableExpr) bool {
	return e.Kind() == ast.SelectKind || e.Kind() == ast.CallKind && e.AsCall().FunctionName() == operators.Index
}

// resolve returns the type of e and its path when e is an access chain rooted at
// a variable of fields; ok is false for anything else, which is left to CEL.
func resolve(e ast.Expr, fields map[string]adapter.Type) (t adapter.Type, path string, ok bool, err error) {
	switch e.Kind() {
	case ast.IdentKind:
		t, ok = fields[e.AsIdent()]
		return t, e.AsIdent(), ok, nil
	case ast.SelectKind:
		s := e.AsSelect()
		if t, path, ok, err = resolve(s.Operand(), fields); !ok || err != nil {
			return t, path, ok, err
		}
		return selectField(t, path, s.FieldName())
	case ast.CallKind:
		c := e.AsCall()
		if c.FunctionName() != operators.Index || len(c.Args()) != 2 {
			return t, "", false, nil
		}
		if t, path, ok, err = resolve(c.Args()[0], fields); !ok || err != nil {
			return t, path, ok, err
		}
		switch t.Kind {
		case adapter.KindList, adapter.KindMap:
			return *t.Elem, path + "[]", true, nil
		case adapter.KindObject:
			// new["ci"] is new.ci; a computed key cannot be checked here.
			if key := c.Args()[1]; key.Kind() == ast.LiteralKind {
				if s, isStr := key.AsLiteral().(types.String); isStr {
					return selectField(t, path, string(s))
				}
			}
			return adapter.Dyn, path + "[]", true, nil
		case adapter.KindDyn:
			return t, path + "[]", true, nil
		}
		return t, path, true, fmt.Errorf("%s is a %s and cannot be indexed", path, t.Kind)
	}
	return t, "", false, nil
}

// selectField is t.name: checked on objects, any key of a map, anything on dyn.
func selectField(t adapter.Type, path, name string) (adapter.Type, string, bool, error) {
	sub := path + "." + name
	switch t.Kind {
	case adapter.KindObject:
		ft, ok := t.Fields[name]
		if !ok {
			return t, sub, true, fmt.Errorf("%s has no field %s (it has %s)", path, name, strings.Join(t.FieldNames(), ", "))
		}
		return ft, sub, true, nil
	case adapter.KindMap:
		return *t.Elem, sub, true, nil
	case adapter.KindDyn:
		return t, sub, true, nil
	}
	return t, sub, true, fmt.Errorf("%s is a %s and has no field %s", path, t.Kind, name)
}
