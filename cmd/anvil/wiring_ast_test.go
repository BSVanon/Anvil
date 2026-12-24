package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

func parseWiringFile(t *testing.T, name string) *ast.File {
	t.Helper()
	file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

func calledName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	}
	return ""
}

// requireTopLevelCalls fails unless function fn of file calls each name as a
// statement of its own body (a plain, go or defer statement, not nested in an
// if or a closure, and not in a comment), each after the one before it.
func requireTopLevelCalls(t *testing.T, name, fn string, calls ...string) {
	t.Helper()
	for _, decl := range parseWiringFile(t, name).Decls {
		fd, ok := decl.(*ast.FuncDecl)
		if !ok || fd.Name.Name != fn || fd.Body == nil {
			continue
		}
		next := 0
		for _, stmt := range fd.Body.List {
			var call *ast.CallExpr
			switch s := stmt.(type) {
			case *ast.ExprStmt:
				call, _ = s.X.(*ast.CallExpr)
			case *ast.GoStmt:
				call = s.Call
			case *ast.DeferStmt:
				call = s.Call
			}
			if call != nil && next < len(calls) && calledName(call) == calls[next] {
				next++
			}
		}
		if next != len(calls) {
			t.Fatalf("%s: %s does not call %q as a statement of its own body, in order after %v", name, fn, calls[next], calls[:next])
		}
		return
	}
	t.Fatalf("%s: function %s not found", name, fn)
}

// requireLiveStartedLiteral fails unless the live path of a function of file
// starts the daemon thing with a literal of type lit whose key is a call of fn
// on exactly the identifiers args: a statement `recv.callee(lit{key: fn(args)})`
// in the body of fn's FuncDecl, nested only in `if recv.callee != nil` blocks
// (so not in a dead branch, a closure or a comment, and not a copy next to a
// literal that dropped the key). The guard may bind the callee first,
// `if start := recv.callee; start != nil { start(lit{...}) }`. Inside a guard
// block nothing before the call may return, branch away or declare one of args
// again (a shadowed name would hand the call another value than the one the
// function built).
func requireLiveStartedLiteral(t *testing.T, name, decl, recv, callee, lit, key, fn string, args ...string) {
	t.Helper()
	for _, d := range parseWiringFile(t, name).Decls {
		fd, ok := d.(*ast.FuncDecl)
		if !ok || fd.Name.Name != decl || fd.Body == nil {
			continue
		}
		if liveStartedLiteral(fd.Body.List, recv, callee, lit, key, fn, args, "", false) {
			return
		}
		t.Fatalf("%s: %s does not start %s.%s with a %s whose %s is %s(%v) on the live path",
			name, decl, recv, callee, lit, key, fn, args)
	}
	t.Fatalf("%s: function %s not found", name, decl)
}

// liveStartedLiteral reports whether list holds the live call. alias is the
// local name the enclosing guard bound the callee to ("" when it did not);
// guarded is true inside an `if recv.callee != nil` block.
func liveStartedLiteral(list []ast.Stmt, recv, callee, lit, key, fn string, args []string, alias string, guarded bool) bool {
	isMember := func(e ast.Expr) bool {
		if id, ok := e.(*ast.Ident); ok {
			return alias != "" && id.Name == alias
		}
		sel, ok := e.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		x, ok := sel.X.(*ast.Ident)
		return ok && x.Name == recv && sel.Sel.Name == callee
	}
	for i, stmt := range list {
		switch s := stmt.(type) {
		case *ast.IfStmt:
			next := alias
			if s.Init != nil {
				bound := boundCallee(s.Init, recv, callee)
				if bound == "" {
					continue
				}
				next = bound
			}
			cond, ok := s.Cond.(*ast.BinaryExpr)
			if !ok || cond.Op != token.NEQ {
				continue
			}
			if s.Init != nil {
				if id, ok := cond.X.(*ast.Ident); !ok || id.Name != next {
					continue
				}
			} else if !isMember(cond.X) {
				continue
			}
			if nilIdent, ok := cond.Y.(*ast.Ident); ok && nilIdent.Name == "nil" &&
				liveStartedLiteral(s.Body.List, recv, callee, lit, key, fn, args, next, true) {
				return true
			}
		case *ast.ExprStmt:
			if guarded && leavesOrShadows(list[:i], args) {
				continue
			}
			call, ok := s.X.(*ast.CallExpr)
			if !ok || !isMember(call.Fun) || len(call.Args) != 1 {
				continue
			}
			comp, ok := call.Args[0].(*ast.CompositeLit)
			if !ok {
				continue
			}
			if id, isIdent := comp.Type.(*ast.Ident); !isIdent || id.Name != lit {
				continue
			}
			for _, element := range comp.Elts {
				kv, ok := element.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				k, _ := kv.Key.(*ast.Ident)
				value, _ := kv.Value.(*ast.CallExpr)
				if k == nil || k.Name != key || value == nil {
					continue
				}
				if f, ok := value.Fun.(*ast.Ident); !ok || f.Name != fn || len(value.Args) != len(args) {
					continue
				}
				match := true
				for i, arg := range value.Args {
					if id, ok := arg.(*ast.Ident); !ok || id.Name != args[i] {
						match = false
					}
				}
				if match {
					return true
				}
			}
		}
	}
	return false
}

// boundCallee returns x for an init statement `x := recv.callee`, else "".
func boundCallee(init ast.Stmt, recv, callee string) string {
	as, ok := init.(*ast.AssignStmt)
	if !ok || as.Tok != token.DEFINE || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
		return ""
	}
	lhs, ok := as.Lhs[0].(*ast.Ident)
	sel, isSel := as.Rhs[0].(*ast.SelectorExpr)
	if !ok || !isSel {
		return ""
	}
	if x, ok := sel.X.(*ast.Ident); !ok || x.Name != recv || sel.Sel.Name != callee {
		return ""
	}
	return lhs.Name
}

// leavesOrShadows reports whether a statement of a guard block, ahead of the
// call, returns, branches away (goto, break, continue) or declares one of args
// again.
func leavesOrShadows(before []ast.Stmt, args []string) bool {
	named := make(map[string]bool, len(args))
	for _, a := range args {
		named[a] = true
	}
	for _, stmt := range before {
		switch s := stmt.(type) {
		case *ast.ReturnStmt, *ast.BranchStmt:
			return true
		case *ast.AssignStmt:
			if s.Tok != token.DEFINE {
				continue
			}
			for _, lhs := range s.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && named[id.Name] {
					return true
				}
			}
		case *ast.DeclStmt:
			gen, ok := s.Decl.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, spec := range gen.Specs {
				if vs, ok := spec.(*ast.ValueSpec); ok {
					for _, id := range vs.Names {
						if named[id.Name] {
							return true
						}
					}
				}
			}
		}
	}
	return false
}
