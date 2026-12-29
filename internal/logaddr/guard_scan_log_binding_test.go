package logaddr

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"

	"golang.org/x/tools/go/packages"
)

type logWrapper struct {
	summary    *functionSummary
	methodExpr bool
	receiver   ast.Expr
	pkg        *packages.Package
	owner      *functionSummary
}

type logBinding struct {
	alias      *types.Var
	wrapper    logWrapper
	plain      bool
	structured bool
	known      bool
}

type boundLogCall struct {
	wrappers   []logWrapper
	plain      bool
	structured bool
	unresolved bool
}

func (c boundLogCall) logs() bool {
	return c.plain || c.structured || slices.ContainsFunc(c.wrappers, func(w logWrapper) bool {
		return len(w.summary.logsParam) != 0
	})
}

// indexLogBindings records explicit bindings by typed variable or field.
// Treat assignments as possible bindings regardless of order or receiver.
func (g *callGraph) indexLogBindings(pkgs []*packages.Package) {
	g.logBindings = make(map[*types.Var][]logBinding)
	g.boundLogs = make(map[*types.Var]boundLogCall)
	for _, pkg := range pkgs {
		if pkg.TypesInfo == nil {
			continue
		}
		info := pkg.TypesInfo
		for _, file := range pkg.Syntax {
			for _, decl := range file.Decls {
				var owner *functionSummary
				if fn, ok := decl.(*ast.FuncDecl); ok {
					if obj, ok := info.Defs[fn.Name].(*types.Func); ok {
						owner = g.functions[obj]
					}
				}
				g.indexLogBindingDecl(pkg, decl, owner)
			}
		}
	}
}

func (g *callGraph) indexLogBindingDecl(pkg *packages.Package, decl ast.Decl, owner *functionSummary) {
	info := pkg.TypesInfo
	bind := func(obj types.Object, rhs ast.Expr) { g.addLogBinding(pkg, obj, rhs, owner) }
	ast.Inspect(decl, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				bind(functionObject(info, lhs), bindingValue(n.Rhs, len(n.Lhs), i))
			}
		case *ast.ValueSpec:
			if len(n.Values) != 0 {
				for i, name := range n.Names {
					bind(info.Defs[name], bindingValue(n.Values, len(n.Names), i))
				}
			}
		case *ast.CompositeLit:
			if typ := info.TypeOf(n); typ != nil {
				if st, ok := typ.Underlying().(*types.Struct); ok {
					for i, elt := range n.Elts {
						if kv, ok := elt.(*ast.KeyValueExpr); ok {
							bind(functionObject(info, kv.Key), kv.Value)
						} else {
							bind(st.Field(i), elt)
						}
					}
				}
			}
		}
		return true
	})
}

func bindingValue(values []ast.Expr, destinations, index int) ast.Expr {
	if len(values) == destinations {
		return values[index]
	}
	// A multi-result expression has no separately indexed binding for this value.
	return nil
}

func functionObject(info *types.Info, expr ast.Expr) types.Object {
	switch e := ast.Unparen(expr).(type) {
	case *ast.Ident:
		return info.ObjectOf(e)
	case *ast.SelectorExpr:
		return info.ObjectOf(e.Sel)
	case *ast.IndexExpr:
		return functionObject(info, e.X)
	case *ast.IndexListExpr:
		return functionObject(info, e.X)
	}
	return nil
}

func (g *callGraph) addLogBinding(pkg *packages.Package, obj types.Object, rhs ast.Expr, owner *functionSummary) {
	dst, ok := obj.(*types.Var)
	if !ok {
		return
	}
	if _, ok := dst.Type().Underlying().(*types.Signature); !ok {
		return
	}

	var binding logBinding
	info := pkg.TypesInfo
	switch src := functionObject(info, rhs).(type) {
	case *types.Var:
		binding.alias = src
	case *types.Func:
		sel, _ := ast.Unparen(rhs).(*ast.SelectorExpr)
		selection := info.Selections[sel]
		binding.known = selection == nil || !types.IsInterface(selection.Recv())
		switch methodPath(src) {
		case "log":
			binding.plain = standardLogWrites(src.Name())
		case "log/slog":
			binding.structured = slogWrites(src.Name())
		default:
			binding.wrapper.summary = g.functions[src.Origin()]
			if selection != nil {
				if selection.Kind() == types.MethodExpr {
					binding.wrapper.methodExpr = true
				}
				if selection.Kind() == types.MethodVal && binding.wrapper.summary != nil {
					binding.wrapper.receiver = sel.X
					binding.wrapper.pkg = pkg
					binding.wrapper.owner = owner
				}
			}
		}
	}
	if lit, ok := ast.Unparen(rhs).(*ast.FuncLit); ok {
		sig := info.TypeOf(lit).(*types.Signature)
		f := &functionSummary{pkg: pkg, body: lit.Body, signature: sig,
			taintsResult: make([]flow, sig.Results().Len()), logsParam: make(map[token.Position]flow)}
		g.logClosures = append(g.logClosures, f)
		binding.wrapper.summary = f
		binding.known = true
	}
	g.logBindings[dst] = append(g.logBindings[dst], binding)
}

func (s *scanner) capturedLogReceiver(wrapper logWrapper) flow {
	if wrapper.owner != nil {
		if wrapper.owner == s.scope {
			return s.expr(wrapper.receiver)
		}
		return wrapper.owner.scanner(s.graph).expr(wrapper.receiver)
	}
	// A package-level initializer has no local parameter or assignment flow.
	return (&scanner{pkg: wrapper.pkg, graph: s.graph}).expr(wrapper.receiver)
}

func (s *scanner) boundLogCall(c *ast.CallExpr) boundLogCall {
	obj, _ := functionObject(s.pkg.TypesInfo, c.Fun).(*types.Var)
	if len(s.graph.logBindings[obj]) == 0 {
		return boundLogCall{unresolved: true}
	}
	if result, ok := s.graph.boundLogs[obj]; ok {
		return result
	}
	var result boundLogCall
	var known bool
	seen := make(map[*types.Var]bool)
	var follow func(*types.Var)
	follow = func(v *types.Var) {
		if seen[v] {
			return
		}
		seen[v] = true
		if len(s.graph.logBindings[v]) == 0 || v.Kind() == types.ParamVar {
			result.unresolved = true
		}
		for _, binding := range s.graph.logBindings[v] {
			result.plain = result.plain || binding.plain
			result.structured = result.structured || binding.structured
			if binding.wrapper.summary != nil && !slices.Contains(result.wrappers, binding.wrapper) {
				result.wrappers = append(result.wrappers, binding.wrapper)
			}
			if binding.alias != nil {
				follow(binding.alias)
			} else {
				known = known || binding.known
				result.unresolved = result.unresolved || !binding.known
			}
		}
	}
	follow(obj)
	result.unresolved = result.unresolved || !known
	s.graph.boundLogs[obj] = result
	return result
}
