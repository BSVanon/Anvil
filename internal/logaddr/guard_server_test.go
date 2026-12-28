package logaddr

import (
	"go/ast"
	"go/types"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

// checkHTTPServers flags a non-test net/http.Server composite literal (or
// new(http.Server)) with no ErrorLog: net/http would log client addresses
// through its default error log, bypassing logaddr.ErrorLog.
func checkHTTPServers(pkg *packages.Package, file *ast.File, out *[]finding) {
	isServer := func(e ast.Expr) bool {
		t := pkg.TypesInfo.TypeOf(e)
		if t == nil {
			return false
		}
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
		}
		n, ok := t.(*types.Named)
		return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "net/http" && n.Obj().Name() == "Server"
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			if !isServer(n) {
				return true
			}
			for _, el := range n.Elts {
				if kv, ok := el.(*ast.KeyValueExpr); ok {
					if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "ErrorLog" {
						if isLogaddrErrorLogCall(pkg, kv.Value) {
							return true
						}
						*out = append(*out, finding{pos: pkg.Fset.Position(kv.Pos()), msg: "http.Server ErrorLog must be logaddr.ErrorLog(); nil falls back to net/http's own logger"})
						return true
					}
				}
			}
			*out = append(*out, finding{pos: pkg.Fset.Position(n.Pos()), msg: "http.Server literal without ErrorLog: set ErrorLog: logaddr.ErrorLog()"})
		case *ast.CallExpr:
			if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "new" && len(n.Args) == 1 && isServer(n.Args[0]) {
				*out = append(*out, finding{pos: pkg.Fset.Position(n.Pos()), msg: "new(http.Server) cannot set ErrorLog in the literal: use a literal with ErrorLog: logaddr.ErrorLog()"})
			}
		}
		return true
	})
}

// isLogaddrErrorLogCall is true for a call of the logaddr package's ErrorLog.
func isLogaddrErrorLogCall(pkg *packages.Package, e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	var id *ast.Ident
	switch f := call.Fun.(type) {
	case *ast.SelectorExpr:
		id = f.Sel
	case *ast.Ident:
		id = f
	default:
		return false
	}
	fn, _ := pkg.TypesInfo.ObjectOf(id).(*types.Func)
	return fn != nil && fn.Name() == "ErrorLog" && fn.Pkg() != nil &&
		strings.HasSuffix(fn.Pkg().Path(), "/internal/logaddr")
}

func TestGuardFailsOnHTTPServerWithoutErrorLog(t *testing.T) {
	bad := map[string]string{
		"literal": `package p
import "net/http"
var s = &http.Server{Addr: ":1"}`,
		"value literal": `package p
import "net/http"
func f() http.Server { return http.Server{} }`,
		"new": `package p
import "net/http"
var s = new(http.Server)`,
	}
	bad["nil ErrorLog"] = `package p
import "net/http"
var s = &http.Server{Addr: ":1", ErrorLog: nil}`
	bad["other logger"] = `package p
import ("net/http"; "log")
var s = &http.Server{Addr: ":1", ErrorLog: log.Default()}`
	for name, src := range bad {
		if got := scanFixture(t, map[string]string{"p/f.go": src}); len(got) == 0 {
			t.Errorf("%s: guard did not flag an http.Server without logaddr.ErrorLog", name)
		}
	}
	ok := `package p
import ("net/http"; "fixture/internal/logaddr")
var s = &http.Server{Addr: ":1", ErrorLog: logaddr.ErrorLog()}`
	if got := scanFixture(t, map[string]string{"p/f.go": ok}); len(got) != 0 {
		t.Errorf("flagged a compliant server: %v", got)
	}
}
