package logaddr

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/packages"
)

// checkFixedReasons also rejects taking Fixed as a function value, which
// would let an indirect call bypass the initializer and constant checks.
func checkFixedReasons(pkg *packages.Package, file *ast.File, out *[]finding) {
	allowed := make(map[*ast.Ident]bool)
	for _, decl := range file.Decls {
		group, ok := decl.(*ast.GenDecl)
		if !ok || group.Tok != token.VAR {
			continue
		}
		for _, spec := range group.Specs {
			for _, value := range spec.(*ast.ValueSpec).Values {
				call, ok := ast.Unparen(value).(*ast.CallExpr)
				if !ok || len(call.Args) != 1 {
					continue
				}
				arg := pkg.TypesInfo.Types[call.Args[0]].Value
				if arg == nil || arg.Kind() != constant.String {
					continue
				}
				switch fn := ast.Unparen(call.Fun).(type) {
				case *ast.SelectorExpr:
					allowed[fn.Sel] = true
				case *ast.Ident:
					allowed[fn] = true
				}
			}
		}
	}
	ast.Inspect(file, func(node ast.Node) bool {
		id, ok := node.(*ast.Ident)
		if !ok || id.Name != "Fixed" || allowed[id] {
			return true
		}
		fn, ok := pkg.TypesInfo.Uses[id].(*types.Func)
		if ok && strings.HasSuffix(methodPath(fn), "/internal/errclass") && fn == fn.Pkg().Scope().Lookup(fn.Name()) {
			*out = append(*out, finding{
				pos: pkg.Fset.Position(id.Pos()),
				msg: "errclass.Fixed requires a package-level var initializer and a constant string argument",
			})
		}
		return true
	})
}
