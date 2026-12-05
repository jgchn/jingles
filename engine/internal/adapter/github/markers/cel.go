package markers

import (
	"strings"

	"cel.dev/cel-go/cel"
	"cel.dev/cel-go/common/ast"
	"cel.dev/cel-go/common/types"
	"cel.dev/cel-go/common/types/ref"
	"cel.dev/cel-go/common/types/traits"

	"github.com/jgchn/jingles/engine/internal/policy"
)

const markedFn = "@marked" // '@' keeps it out of reach of expression authors

// marked(comment) joins every expression environment wherever this adapter is
// linked in.
func init() {
	policy.Extend(
		cel.Macros(cel.GlobalMacro("marked", 1, expandMarked)),
		cel.Function(markedFn, cel.Overload("marked_dyn_string",
			[]*cel.Type{cel.DynType, cel.StringType}, cel.BoolType,
			cel.BinaryBinding(marked))),
	)
}

// expandMarked turns marked(x) into @marked(x, me), so the function needs no
// state of its own and one compiled program serves every owner.
func expandMarked(eh cel.MacroExprFactory, _ ast.Expr, args []ast.Expr) (ast.Expr, *cel.Error) {
	return eh.NewCall(markedFn, args[0], eh.NewIdent(policy.VarMe)), nil
}

// marked is marked(comment) from DESIGN Part 5: true when the comment's author is
// me and its body, or its review's body, ends with a Jingles marker line. Since
// Jingles posts as me, the author alone cannot tell its comments from mine; the
// marker can, and only api-proxy writes markers. Null, or anything that is not
// an object, is false.
func marked(comment, me ref.Val) ref.Val {
	who, _ := me.(types.String)
	if who == "" || !strings.EqualFold(authorLogin(comment), string(who)) {
		return types.False
	}
	if _, ok := TrailingMarker(str(field(comment, "body"))); ok {
		return types.True
	}
	if _, ok := TrailingMarker(str(field(field(comment, "pullRequestReview"), "body"))); ok {
		return types.True
	}
	return types.False
}

// authorLogin reads GraphQL's author.login or REST's user.login.
func authorLogin(c ref.Val) string {
	if login := str(field(field(c, "author"), "login")); login != "" {
		return login
	}
	return str(field(field(c, "user"), "login"))
}

func field(v ref.Val, key string) ref.Val {
	m, ok := v.(traits.Mapper)
	if !ok {
		return nil
	}
	out, found := m.Find(types.String(key))
	if !found {
		return nil
	}
	return out
}

func str(v ref.Val) string {
	s, _ := v.(types.String)
	return string(s)
}
