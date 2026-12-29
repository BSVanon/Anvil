package logaddr

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"
)

func privateDiagnosticType(t types.Type) bool {
	if t == nil {
		return false
	}
	if types.Unalias(t) == types.Universe.Lookup("error").Type() {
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
	switch fn.Name() {
	case "Debug", "DebugContext", "Info", "InfoContext", "Warn", "WarnContext",
		"Error", "ErrorContext", "Log", "LogAttrs", "With", "NewRecord":
		return true
	}
	return false
}

// logFlows records the original log site even when a call reaches it through
// several helpers. Concrete sources are reported where they enter that chain.
func (s *scanner) logFlows(c *ast.CallExpr, visit func(token.Position, flow)) {
	if s.isLogCall(c) {
		var value flow
		for _, arg := range c.Args {
			value = value.join(s.expr(arg))
			if s.isPeerRecord(arg) {
				value = value.join(flow{0: peerAddr})
			}
			if forbiddenLogType(s.pkg.TypesInfo.TypeOf(arg)) {
				value = value.join(flow{0: request})
			}
		}
		if !s.privateDiagnosticSink(c) {
			value = value.keep(allTaint &^ privateDiagnostic)
		}
		if len(value) != 0 {
			visit(s.pkg.Fset.Position(c.Pos()), value)
		}
	}
	targets := s.logCallTargets(c)
	if len(targets) == 0 {
		return
	}
	inputs := s.actualInputs(c)
	for _, target := range targets {
		for sink, transfer := range target.logsParam {
			if f := substitute(transfer, inputs, target.signature, false); len(f) != 0 {
				visit(sink, f)
			}
		}
	}
}

func (g *callGraph) report(report *scanReport) {
	seen := make(map[finding]bool)
	for _, f := range g.ordered {
		s := f.scanner(g)
		ast.Inspect(f.body, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			pos := f.pkg.Fset.Position(c.Pos())
			if res := s.resolution(c); res.unresolved != "" {
				report.unresolved = append(report.unresolved, finding{pos: pos, msg: "unresolved: " + res.unresolved})
			}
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
			})
			return true
		})
	}
}
