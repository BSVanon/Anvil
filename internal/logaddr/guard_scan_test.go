package logaddr

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

// The scan below is the guard: a best-effort, intra-procedural taint check,
// not a proof. It cannot see an address that crosses a function boundary,
// is built by reflection, or is logged by a third-party library; the
// http.Server ErrorLog check and logaddr.ErrorLog cover the one standard
// library path known to log client addresses on its own.
//
// It is a small taint analysis over the typed syntax
// of non-test code. Within one top-level function (closures included) a value
// is tainted when it comes from a client-address source, or from an
// expression or assignment that carries a tainted value. A tainted value that
// reaches a log call is a finding, unless it went through the logaddr package
// first. It is not inter-procedural: an address returned from one function
// and logged in another is out of its sight, so source reads must not be
// wrapped in helpers that hand the raw address on. Every such helper in the
// tree today (clientkey, the route guard) is read by the scan as a source of
// its own, so its callers are covered.

// addressHeaders are the request headers that name a client.
var addressHeaders = map[string]bool{
	"x-forwarded-for": true, "x-real-ip": true, "forwarded": true,
}

// messagingFamilies are the path segments (packages) and file-name prefixes
// (files in a mixed package) of code that never logs a client address or
// destination, whatever log.client_addresses says. It may not use logaddr.
var messagingFamilies = []string{
	"messaging", "messagebox", "queue", "capbox", "pool", "feed", "feeds", "claim", "push", "relay", "ohttp",
}

type finding struct {
	pos token.Position
	msg string
}

func (f finding) String() string { return fmt.Sprintf("%s: %s", f.pos, f.msg) }

type scanner struct {
	pkg     *packages.Package
	tainted map[types.Object]bool
	out     *[]finding
}

// scanPackages returns every finding in the non-test files of pkgs.
func scanPackages(pkgs []*packages.Package) []finding {
	var out []finding
	for _, pkg := range pkgs {
		if pkg.TypesInfo == nil {
			continue
		}
		for i, file := range pkg.Syntax {
			name := pkg.CompiledGoFiles[i]
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			checkMessagingImport(pkg, file, name, &out)
			checkHTTPServers(pkg, file, &out)
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Body == nil {
					continue
				}
				s := &scanner{pkg: pkg, tainted: map[types.Object]bool{}, out: &out}
				s.function(fn.Body)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].String() < out[j].String() })
	return out
}

func isMessagingFile(pkgPath, file string) bool {
	segs := strings.Split(pkgPath, "/")
	base := filepath.Base(file)
	for _, fam := range messagingFamilies {
		for _, seg := range segs {
			if seg == fam {
				return true
			}
		}
		if strings.HasPrefix(base, fam) {
			return true
		}
	}
	return false
}

func checkMessagingImport(pkg *packages.Package, file *ast.File, name string, out *[]finding) {
	if !isMessagingFile(pkg.PkgPath, name) {
		return
	}
	for _, imp := range file.Imports {
		if strings.HasSuffix(strings.Trim(imp.Path.Value, `"`), "/internal/logaddr") {
			*out = append(*out, finding{pkg.Fset.Position(imp.Pos()),
				"messaging-family code imports logaddr; it must never log a client address or destination"})
		}
	}
}

// function marks taint to a fixpoint, then reports tainted log arguments.
func (s *scanner) function(body *ast.BlockStmt) {
	for changed := true; changed; {
		changed = false
		ast.Inspect(body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				changed = s.assign(n.Lhs, n.Rhs) || changed
			case *ast.ValueSpec:
				lhs := make([]ast.Expr, len(n.Names))
				for i, id := range n.Names {
					lhs[i] = id
				}
				changed = s.assign(lhs, n.Values) || changed
			case *ast.RangeStmt:
				if s.expr(n.X) {
					for _, e := range []ast.Expr{n.Key, n.Value} {
						changed = s.mark(e) || changed
					}
				}
			}
			return true
		})
	}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || !s.isLogCall(call) {
			return true
		}
		for _, a := range call.Args {
			if s.expr(a) {
				*s.out = append(*s.out, finding{s.pkg.Fset.Position(call.Pos()),
					"client address reaches a log call without logaddr (" + exprString(a) + ")"})
				break
			}
		}
		return true
	})
}

func (s *scanner) assign(lhs, rhs []ast.Expr) bool {
	changed := false
	for i, l := range lhs {
		var t bool
		if len(rhs) == len(lhs) {
			t = s.expr(rhs[i])
		} else {
			for _, r := range rhs { // x, y := f(tainted)
				t = t || s.expr(r)
			}
		}
		if t {
			changed = s.mark(l) || changed
		}
	}
	return changed
}

func (s *scanner) mark(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	if !ok || id.Name == "_" {
		return false
	}
	obj := s.pkg.TypesInfo.ObjectOf(id)
	if obj == nil || s.tainted[obj] || !carriesText(obj.Type()) {
		return false
	}
	s.tainted[obj] = true
	return true
}

// carriesText is false for types that cannot hold an address: bool, numbers,
// errors-as-nil, funcs. A bool such as clientkey.Forwarded says only that a
// header exists.
func carriesText(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Info()&(types.IsString) != 0
	case *types.Signature, *types.Tuple:
		return false
	}
	return true
}

func (s *scanner) typeOK(e ast.Expr) bool {
	tv, ok := s.pkg.TypesInfo.Types[e]
	if !ok {
		return true
	}
	if tt, isTuple := tv.Type.(*types.Tuple); isTuple {
		for i := 0; i < tt.Len(); i++ {
			if carriesText(tt.At(i).Type()) {
				return true
			}
		}
		return false
	}
	return carriesText(tv.Type)
}

// expr reports whether e carries a client address.
func (s *scanner) expr(e ast.Expr) bool {
	if e == nil || !s.typeOK(e) {
		return false
	}
	switch e := e.(type) {
	case *ast.Ident:
		return s.tainted[s.pkg.TypesInfo.ObjectOf(e)]
	case *ast.BasicLit, *ast.FuncLit:
		return false
	case *ast.SelectorExpr:
		if e.Sel.Name == "RemoteAddr" {
			return true
		}
		return s.expr(e.X)
	case *ast.CallExpr:
		return s.call(e)
	case *ast.ParenExpr:
		return s.expr(e.X)
	case *ast.StarExpr:
		return s.expr(e.X)
	case *ast.UnaryExpr:
		return s.expr(e.X)
	case *ast.BinaryExpr:
		return s.expr(e.X) || s.expr(e.Y)
	case *ast.IndexExpr:
		return s.expr(e.X)
	case *ast.SliceExpr:
		return s.expr(e.X)
	case *ast.TypeAssertExpr:
		return s.expr(e.X)
	case *ast.CompositeLit:
		for _, el := range e.Elts {
			if kv, ok := el.(*ast.KeyValueExpr); ok {
				el = kv.Value
			}
			if s.expr(el) {
				return true
			}
		}
	}
	return false
}

func (s *scanner) call(c *ast.CallExpr) bool {
	fn := s.callee(c)
	if fn != nil && fn.Pkg() != nil {
		path := fn.Pkg().Path()
		switch {
		case strings.HasSuffix(path, "/internal/logaddr"):
			return false // the sanctioned way out
		case strings.HasSuffix(path, "/internal/clientkey"):
			return true // IP, Peer, Key: string results are addresses or keys of them
		}
		if sel, ok := c.Fun.(*ast.SelectorExpr); ok && isHeaderRead(fn, sel.Sel.Name) && len(c.Args) > 0 {
			if lit, ok := c.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
				if addressHeaders[strings.ToLower(strings.Trim(lit.Value, "`\""))] {
					return true
				}
			}
		}
	}
	if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
		if sel.Sel.Name == "RemoteAddr" {
			return true
		}
		if s.expr(sel.X) {
			return true
		}
	}
	for _, a := range c.Args {
		if s.expr(a) {
			return true
		}
	}
	return false
}

func isHeaderRead(fn *types.Func, name string) bool {
	if fn.Pkg().Path() != "net/http" {
		return false
	}
	switch name {
	case "Get", "Values", "Peek":
		return true
	}
	return false
}

func (s *scanner) callee(c *ast.CallExpr) *types.Func {
	var id *ast.Ident
	switch f := c.Fun.(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return nil
	}
	fn, _ := s.pkg.TypesInfo.ObjectOf(id).(*types.Func)
	return fn
}

// isLogCall is true for the log and log/slog packages, methods of their
// loggers, and wrappers by the names the tree uses (warn, logf, ...).
func (s *scanner) isLogCall(c *ast.CallExpr) bool {
	if fn := s.callee(c); fn != nil && fn.Pkg() != nil {
		switch fn.Pkg().Path() {
		case "log", "log/slog":
			return true
		case "fmt", "errors":
			return false
		}
	}
	var name string
	switch f := c.Fun.(type) {
	case *ast.Ident:
		name = f.Name
	case *ast.SelectorExpr:
		name = f.Sel.Name
	}
	name = strings.ToLower(name)
	switch name {
	case "warn", "warnf", "warning", "logf", "debugf", "infof", "logger", "log":
		return true
	}
	return strings.HasSuffix(name, "logf")
}

func exprString(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.SelectorExpr:
		return exprString(e.X) + "." + e.Sel.Name
	case *ast.CallExpr:
		return exprString(e.Fun) + "(...)"
	case *ast.BasicLit:
		return e.Value
	}
	return fmt.Sprintf("%T", e)
}
