package logaddr

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

func privateDiagnosticType(t types.Type) bool {
	if t == nil {
		return false
	}
	if types.Implements(t, types.Universe.Lookup("error").Type().Underlying().(*types.Interface)) {
		return true
	}
	path, name, _ := namedType(t)
	switch path {
	case "github.com/bsv-blockchain/go-sdk/chainhash", "github.com/libsv/go-p2p/chaincfg/chainhash":
		return name == "Hash"
	case "github.com/bsv-blockchain/go-sdk/transaction":
		return name == "Outpoint"
	}
	return false
}

func (s *scanner) privateDiagnosticSink(c *ast.CallExpr) bool {
	fn := s.callee(c)
	if methodPath(fn) != "log/slog" {
		return true
	}
	if fn.Signature().Recv() != nil {
		return true
	}
	return slogWrites(fn.Name())
}

func slogWrites(name string) bool {
	switch name {
	case "Debug", "DebugContext", "Info", "InfoContext", "Warn", "WarnContext",
		"Error", "ErrorContext", "Log", "LogAttrs", "With", "NewRecord":
		return true
	}
	return false
}

// logFlows records the original log site even when a call reaches it through
// several helpers. Concrete sources are reported where they enter that chain.
func (s *scanner) logFlows(c *ast.CallExpr, visit func(token.Position, flow), visitCapture func(*functionSummary, token.Position, flow)) {
	bound := s.boundLogCall(c)
	directBinding := bound.plain || bound.structured
	if directBinding || s.isLogCall(c) {
		structured := bound.structured || methodPath(s.callee(c)) == "log/slog"
		var value flow
		for _, arg := range c.Args {
			value = value.join(s.rendered(arg, structured))
			if forbiddenLogType(s.pkg.TypesInfo.TypeOf(arg)) {
				value = value.join(flow{0: request})
			}
		}
		if !directBinding && !s.privateDiagnosticSink(c) {
			value = value.keep(allTaint &^ privateDiagnostic)
		}
		if len(value) != 0 {
			visit(s.pkg.Fset.Position(c.Pos()), value)
		}
	}
	targets := s.logCallTargets(c)
	if len(targets) == 0 && len(bound.wrappers) == 0 {
		return
	}
	inputs := s.actualInputs(c)
	for _, target := range targets {
		target.visitLogFlows(inputs, visit)
	}
	for _, wrapper := range bound.wrappers {
		actual := inputs
		if wrapper.methodExpr {
			// A method expression takes its receiver as its first argument.
			actual = inputs[1:]
		} else if wrapper.receiver != nil {
			receiver := s.capturedLogReceiver(wrapper)
			if wrapper.owner != nil && wrapper.owner != s.scope {
				// Receiver inputs belong to the binding function. Its callers
				// supply them, so summarize them there when the binding is used.
				if visitCapture != nil {
					wrapper.summary.visitLogFlows([]flow{nil, receiver}, func(sink token.Position, value flow) {
						visitCapture(wrapper.owner, sink, value)
					})
				}
				bits := receiver[0]
				receiver = nil
				if bits != 0 {
					receiver = flow{0: bits}
				}
			}
			actual = slices.Clone(inputs)
			actual[1] = receiver
		}
		wrapper.summary.visitLogFlows(actual, visit)
	}
}

func (f *functionSummary) visitLogFlows(inputs []flow, visit func(token.Position, flow)) {
	for sink, transfer := range f.logsParam {
		if value := substitute(transfer, inputs, f.signature, false); len(value) != 0 {
			visit(sink, value)
		}
	}
}

func (g *callGraph) report(pkgs []*packages.Package, report *scanReport) {
	if !g.localOnly {
		g.reportInitializerCalls(pkgs, report)
	}
	seen := make(map[finding]bool)
	for _, f := range g.ordered {
		s := f.scanner(g)
		ast.Inspect(f.body, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			pos := f.pkg.Fset.Position(c.Pos())
			s.reportUnresolvedCall(c, report)
			s.logFlows(c, func(sink token.Position, value flow) {
				bits := value[0]
				if g.localOnly {
					bits &= addr
				}
				var kinds []string
				for _, kind := range []struct {
					bit   taint
					label string
				}{
					{addr | peerAddr, "client address"}, {request | payment, "request text"}, {upstream, "upstream text"},
					{privateDiagnostic, "private diagnostic"},
				} {
					if bits&kind.bit != 0 {
						kinds = append(kinds, kind.label)
					}
				}
				if len(kinds) == 0 {
					return
				}
				msg := strings.Join(kinds, ", ") + " reaches a log call"
				if sink != pos {
					msg += " at " + sink.String()
				}
				finding := finding{pos: pos, msg: msg, sink: sink, bits: bits}
				if !seen[finding] {
					report.findings = append(report.findings, finding)
					seen[finding] = true
				}
			}, nil)
			return true
		})
	}
}

func (s *scanner) reportUnresolvedCall(c *ast.CallExpr, report *scanReport) {
	reason := s.resolution(c).unresolved
	if reason == "" {
		return
	}
	if reason == unresolvedFunctionField {
		// Preserve the existing field diagnostic unless all indexed bindings
		// are known and the field is covered by the log-flow model.
		if bound := s.boundLogCall(c); !bound.unresolved && bound.logs() {
			return
		}
	}
	pos := s.pkg.Fset.Position(c.Pos())
	report.unresolved = append(report.unresolved, finding{pos: pos, msg: "unresolved: " + reason})
}

func (g *callGraph) reportInitializerCalls(pkgs []*packages.Package, report *scanReport) {
	for _, pkg := range pkgs {
		if pkg.TypesInfo == nil {
			continue
		}
		s := &scanner{pkg: pkg, graph: g}
		for _, init := range pkg.TypesInfo.InitOrder {
			ast.Inspect(init.Rhs, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					s.reportUnresolvedCall(c, report)
				}
				return true
			})
		}
	}
}
