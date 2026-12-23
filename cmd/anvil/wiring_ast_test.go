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

// requireKeyedCall fails unless some composite literal of type lit in file has
// the field key set to a call of fn.
func requireKeyedCall(t *testing.T, name, lit, key, fn string) {
	t.Helper()
	found := false
	ast.Inspect(parseWiringFile(t, name), func(n ast.Node) bool {
		comp, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		if id, isIdent := comp.Type.(*ast.Ident); !isIdent || id.Name != lit {
			return true
		}
		for _, element := range comp.Elts {
			kv, ok := element.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			k, _ := kv.Key.(*ast.Ident)
			call, _ := kv.Value.(*ast.CallExpr)
			if k != nil && k.Name == key && call != nil && calledName(call) == fn {
				found = true
			}
		}
		return true
	})
	if !found {
		t.Fatalf("%s: no %s literal sets %s from a call of %s", name, lit, key, fn)
	}
}
