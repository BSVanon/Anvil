package logaddr

import (
	"go/ast"
	"go/token"
	"go/types"

	"golang.org/x/tools/go/packages"
)

type writerArgument struct {
	expr ast.Expr
	info *types.Info
}

func isWriter(t types.Type) bool {
	path, name, pointer := namedType(t)
	return path == "io" && name == "Writer" && !pointer
}

// indexWriterArguments binds an io.Writer parameter to its callers when an
// unexported function is used only by direct calls and the parameter cannot
// be reassigned. Otherwise the scan falls back to interface dispatch.
func (g *callGraph) indexWriterArguments(pkgs []*packages.Package) {
	type writerCall struct {
		args []ast.Expr
		info *types.Info
	}
	calls := make(map[*types.Func][]writerCall)
	references := make(map[*types.Func]int)
	for _, pkg := range pkgs {
		info := pkg.TypesInfo
		for _, obj := range info.Uses {
			if fn, ok := obj.(*types.Func); ok {
				references[fn]++
			}
		}
		for _, file := range pkg.Syntax {
			ast.Inspect(file, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				id, ok := ast.Unparen(call.Fun).(*ast.Ident)
				if fn, matched := info.Uses[id].(*types.Func); ok && matched && !fn.Exported() &&
					fn.Signature().Recv() == nil && len(call.Args) == fn.Signature().Params().Len() && !call.Ellipsis.IsValid() {
					calls[fn] = append(calls[fn], writerCall{call.Args, info})
				}
				return true
			})
		}
	}

	g.writers = make(map[*types.Var][]writerArgument)
	for fn, sites := range calls {
		summary := g.functions[fn]
		if summary == nil || len(sites) != references[fn] {
			continue
		}
		for i := 0; i < summary.signature.Params().Len(); i++ {
			param := summary.signature.Params().At(i)
			if isWriter(param.Type()) && !writerReassigned(summary, param) {
				for _, site := range sites {
					g.writers[param] = append(g.writers[param], writerArgument{site.args[i], site.info})
				}
			}
		}
	}
}

func writerReassigned(summary *functionSummary, param *types.Var) bool {
	info := summary.pkg.TypesInfo
	isParam := func(expr ast.Expr) bool {
		id, ok := ast.Unparen(expr).(*ast.Ident)
		return ok && info.Uses[id] == param
	}
	found := false
	ast.Inspect(summary.body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.AssignStmt:
			for _, lhs := range n.Lhs {
				found = found || isParam(lhs)
			}
		case *ast.RangeStmt:
			found = found || isParam(n.Key) || isParam(n.Value)
		case *ast.UnaryExpr:
			found = found || n.Op == token.AND && isParam(n.X)
		}
		return !found
	})
	return found
}

func (s *scanner) logCallTargets(c *ast.CallExpr) []*functionSummary {
	if !s.graph.localOnly {
		sel, selection := s.selection(c)
		fn := s.callee(c)
		if selection != nil && selection.Kind() == types.MethodVal && isWriter(selection.Recv()) && fn != nil && fn.Name() == "Write" {
			resolved, ok := s.graph.writerTargets(writerArgument{sel.X, s.pkg.TypesInfo}, fn, make(map[*types.Var]bool))
			if ok {
				return resolved.targets
			}
		}
	}
	return s.resolution(c).targets
}

func (g *callGraph) writerTargets(arg writerArgument, fn *types.Func, visiting map[*types.Var]bool) (callResolution, bool) {
	typ := arg.info.TypeOf(arg.expr)
	if typ == nil {
		return callResolution{}, false
	}
	if !types.IsInterface(typ) {
		var result callResolution
		method, index, _ := types.LookupFieldOrMethod(typ, false, fn.Pkg(), fn.Name())
		if len(index) > 1 {
			// A promoted method can still dispatch through an embedded interface.
			return callResolution{}, false
		}
		if impl, ok := method.(*types.Func); ok {
			if target := g.functions[impl.Origin()]; target != nil {
				result.targets = append(result.targets, target)
			}
		}
		return result, true
	}
	if !isWriter(typ) {
		return g.interfaceTargets(typ, fn), true
	}
	switch expr := ast.Unparen(arg.expr).(type) {
	case *ast.Ident:
		param, _ := arg.info.Uses[expr].(*types.Var)
		if len(g.writers[param]) == 0 || visiting[param] {
			return callResolution{}, false
		}
		visiting[param] = true
		defer delete(visiting, param)
		return g.joinWriterTargets(g.writers[param], fn, visiting)
	case *ast.CallExpr:
		sel, ok := ast.Unparen(expr.Fun).(*ast.SelectorExpr)
		if !ok || expr.Ellipsis.IsValid() {
			return callResolution{}, false
		}
		factory, _ := arg.info.Uses[sel.Sel].(*types.Func)
		if methodPath(factory) != "io" || factory.Name() != "MultiWriter" {
			return callResolution{}, false
		}
		// MultiWriter forwards Write only to the supplied writers.
		writers := make([]writerArgument, 0, len(expr.Args))
		for _, writer := range expr.Args {
			writers = append(writers, writerArgument{writer, arg.info})
		}
		return g.joinWriterTargets(writers, fn, visiting)
	}
	return callResolution{}, false
}

func (g *callGraph) joinWriterTargets(args []writerArgument, fn *types.Func, visiting map[*types.Var]bool) (callResolution, bool) {
	var result callResolution
	for _, arg := range args {
		resolved, ok := g.writerTargets(arg, fn, visiting)
		if !ok {
			return callResolution{}, false
		}
		if resolved.unresolved != "" {
			result.unresolved = resolved.unresolved
		}
		result.targets = append(result.targets, resolved.targets...)
	}
	return result, true
}
