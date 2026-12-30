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

// The guard follows typed syntax across non-test code in the module. It
// tracks local assignments and calls resolved by type. Reflection, channels,
// package state, unresolved function values and dependency bodies are outside
// its flow analysis. Unresolved callable bindings are reported separately.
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
	pos  token.Position
	msg  string
	sink token.Position
	bits taint
}

func (f finding) String() string { return fmt.Sprintf("%s: %s", f.pos, f.msg) }

type taint uint8

const (
	addr taint = 1 << iota
	request
	upstream
	peerAddr          // Peer record reads use the same address sanitizer as addr.
	payment           // Parsed payment material, including numeric fields.
	privateDiagnostic // Errors and transaction identifiers, including formatted text.
	allTaint          = addr | request | upstream | peerAddr | payment | privateDiagnostic
)

// flow records allowed bits per input. Slot zero contains concrete sources;
// the remaining slots describe what survives from a receiver or parameter.
// Flows are immutable so that assignments can share them.
type flow map[int]taint

func (f flow) join(other flow) flow {
	for slot, bits := range other {
		if f[slot]&bits != bits {
			out := make(flow, len(f)+len(other))
			for i, old := range f {
				out[i] = old
			}
			for i, newBits := range other {
				out[i] |= newBits
			}
			return out
		}
	}
	return f
}

func (f flow) keep(mask taint) flow {
	if mask == allTaint || len(f) == 0 {
		return f
	}
	if mask == 0 {
		return nil
	}
	var out flow
	for slot, bits := range f {
		if bits &= mask; bits != 0 {
			if out == nil {
				out = make(flow)
			}
			out[slot] = bits
		}
	}
	return out
}

type scanner struct {
	pkg     *packages.Package
	tainted map[types.Object]flow
	graph   *callGraph
	scope   *functionSummary
}

type scanReport struct {
	findings   []finding
	unresolved []finding
}

func scanModule(pkgs []*packages.Package, localOnly bool) scanReport {
	var report scanReport
	graph := newCallGraph()
	graph.localOnly = localOnly
	for _, pkg := range pkgs {
		if pkg.TypesInfo == nil {
			continue
		}
		if !localOnly {
			graph.addTypes(pkg)
		}
		for i, file := range pkg.Syntax {
			name := pkg.CompiledGoFiles[i]
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			checkMessagingImport(pkg, file, name, &report.findings)
			checkHTTPServers(pkg, file, &report.findings)
			checkFixedReasons(pkg, file, &report.findings)
			for _, decl := range file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
					graph.addFunction(pkg, fn)
				}
			}
		}
	}
	if !localOnly {
		graph.indexWriterArguments(pkgs)
		graph.indexLogBindings(pkgs)
		graph.summarize()
	}
	graph.report(pkgs, &report)
	for _, entries := range [][]finding{report.findings, report.unresolved} {
		sort.Slice(entries, func(i, j int) bool { return entries[i].String() < entries[j].String() })
	}
	return report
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
			*out = append(*out, finding{pos: pkg.Fset.Position(imp.Pos()), msg: "messaging-family code imports logaddr; it must never log a client address or destination"})
		}
	}
}

// propagate follows assignments and JSON output parameters to a local fixpoint.
func (s *scanner) propagate(body *ast.BlockStmt) {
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
				t := s.expr(n.X)
				for _, e := range []ast.Expr{n.Key, n.Value} {
					changed = s.mark(e, t) || changed
				}
			case *ast.CallExpr:
				changed = s.decode(n) || changed
			case *ast.CompositeLit:
				changed = s.markMeshEnvelopeCallback(n) || changed
			}
			return true
		})
	}
}

func (s *scanner) assign(lhs, rhs []ast.Expr) bool {
	changed := false
	for i, l := range lhs {
		changed = s.mark(l, s.assignedComponent(s.pkg.TypesInfo.TypeOf(l), rhs, i)) || changed
	}
	return changed
}

// component handles both a list of expressions and a single multi-result call.
func (s *scanner) component(list []ast.Expr, i int) flow {
	if len(list) == 1 {
		if c, ok := ast.Unparen(list[0]).(*ast.CallExpr); ok {
			return s.call(c, i)
		}
	}
	if i < len(list) {
		return s.expr(list[i])
	}
	return nil
}

func rootIdent(e ast.Expr) *ast.Ident {
	switch e := e.(type) {
	case *ast.Ident:
		return e
	case *ast.SelectorExpr:
		return rootIdent(e.X)
	case *ast.IndexExpr:
		return rootIdent(e.X)
	case *ast.StarExpr:
		return rootIdent(e.X)
	case *ast.UnaryExpr:
		if e.Op == token.AND {
			return rootIdent(e.X)
		}
	case *ast.ParenExpr:
		return rootIdent(e.X)
	}
	return nil
}

func (s *scanner) mark(e ast.Expr, t flow) bool {
	if len(t) == 0 {
		return false
	}
	// A designated peer field is a source at the read. Reassigning that
	// field does not make unrelated fields of its containing record addresses.
	if sel, ok := e.(*ast.SelectorExpr); ok && s.peerAddressField(sel) {
		t = t.keep(allTaint &^ (addr | peerAddr))
	}
	if t = t.keep(flowMask(s.pkg.TypesInfo.TypeOf(e))); len(t) == 0 {
		return false
	}
	id := rootIdent(e)
	if id == nil || id.Name == "_" {
		return false
	}
	obj, _ := s.pkg.TypesInfo.ObjectOf(id).(*types.Var)
	if obj == nil || obj.Pkg() != nil && obj.Parent() == obj.Pkg().Scope() {
		return false
	}
	before := s.tainted[obj]
	for slot, bits := range t {
		if before[slot]&bits != bits {
			s.tainted[obj] = before.join(t)
			return true
		}
	}
	return false
}

// carriesText is false for scalars other than strings and for function values.
func carriesText(t types.Type) bool {
	if t == nil {
		return false
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return u.Info()&types.IsString != 0
	case *types.Signature, *types.Tuple:
		return false
	}
	return true
}

func (s *scanner) expr(e ast.Expr) flow {
	if e == nil {
		return nil
	}
	t := s.pkg.TypesInfo.TypeOf(e)
	mask := flowMask(t)
	if tuple, ok := t.(*types.Tuple); ok {
		for i := 0; i < tuple.Len(); i++ {
			mask |= flowMask(tuple.At(i).Type())
		}
	}
	if mask == 0 {
		return nil
	}
	value := s.exprValue(e)
	if !s.graph.localOnly && privateDiagnosticType(t) {
		value = value.join(flow{0: privateDiagnostic})
	}
	return value.keep(mask)
}

func (s *scanner) exprValue(e ast.Expr) flow {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return s.tainted[s.pkg.TypesInfo.ObjectOf(e)]
	case *ast.SelectorExpr:
		f := s.peerFieldInput(e, s.expr(e.X))
		f = s.paymentField(e, f)
		if bits := s.fieldSource(e); bits != 0 {
			return f.join(flow{0: bits})
		}
		return f
	case *ast.CallExpr:
		if tuple, ok := s.pkg.TypesInfo.TypeOf(e).(*types.Tuple); ok {
			var f flow
			for i := 0; i < tuple.Len(); i++ {
				f = f.join(s.call(e, i))
			}
			return f
		}
		return s.call(e, 0)
	case *ast.StarExpr:
		return s.expr(e.X)
	case *ast.UnaryExpr:
		if e.Op != token.ARROW {
			return s.expr(e.X)
		}
	case *ast.BinaryExpr:
		return s.expr(e.X).join(s.expr(e.Y))
	case *ast.IndexExpr:
		return s.expr(e.X)
	case *ast.SliceExpr:
		return s.expr(e.X)
	case *ast.TypeAssertExpr:
		return s.expr(e.X)
	case *ast.CompositeLit:
		return s.compositeFlow(e)
	}
	return nil
}

// isLogCall is true for the log and log/slog packages, methods of their
// loggers, and wrappers by the names the tree uses (warn, logf, ...).
func (s *scanner) isLogCall(c *ast.CallExpr) bool {
	if fn := s.callee(c); fn != nil && fn.Pkg() != nil {
		if !s.graph.localOnly && s.graph.functions[fn.Origin()] != nil {
			return false
		}
		switch fn.Pkg().Path() {
		case "log":
			return standardLogWrites(fn.Name())
		case "log/slog":
			switch fn.Name() {
			case "Any", "AnyValue", "Group", "GroupAttrs", "GroupValue":
				return false
			default:
				return true
			}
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

func standardLogWrites(name string) bool {
	switch name {
	case "Print", "Println", "Printf", "Fatal", "Fatalln", "Fatalf", "Panic", "Panicln", "Panicf", "Output", "New", "SetPrefix":
		return true
	}
	return false
}
