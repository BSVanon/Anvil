package logaddr

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"strings"

	"golang.org/x/tools/go/packages"
)

func (s *scanner) callee(c *ast.CallExpr) *types.Func {
	var id *ast.Ident
	fun := ast.Unparen(c.Fun)
	switch generic := fun.(type) {
	case *ast.IndexExpr:
		fun = ast.Unparen(generic.X)
	case *ast.IndexListExpr:
		fun = ast.Unparen(generic.X)
	}
	switch f := fun.(type) {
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

const maxImplementations = 32

type functionSummary struct {
	pkg          *packages.Package
	body         *ast.BlockStmt
	signature    *types.Signature
	logsParam    map[token.Position]flow
	taintsResult []flow
}

type callResolution struct {
	targets    []*functionSummary
	unresolved string
}

type interfaceMethod struct {
	receiver types.Type
	method   *types.Func
}

type callGraph struct {
	localOnly  bool
	functions  map[*types.Func]*functionSummary
	ordered    []*functionSummary
	concrete   map[string][]*types.Named
	calls      map[*ast.CallExpr]callResolution
	interfaces map[interfaceMethod]callResolution
	writers    map[*types.Var][]writerArgument
}

func newCallGraph() *callGraph {
	return &callGraph{
		functions:  make(map[*types.Func]*functionSummary),
		calls:      make(map[*ast.CallExpr]callResolution),
		concrete:   make(map[string][]*types.Named),
		interfaces: make(map[interfaceMethod]callResolution),
	}
}

func (g *callGraph) addTypes(pkg *packages.Package) {
	for _, obj := range pkg.TypesInfo.Defs {
		if name, ok := obj.(*types.TypeName); ok && !name.IsAlias() {
			if typ, ok := name.Type().(*types.Named); ok && !types.IsInterface(typ) {
				methods := types.NewMethodSet(types.NewPointer(typ))
				seen := make(map[string]bool)
				for i := 0; i < methods.Len(); i++ {
					method := methods.At(i).Obj().Name()
					if !seen[method] {
						g.concrete[method] = append(g.concrete[method], typ)
						seen[method] = true
					}
				}
			}
		}
	}
}

func (g *callGraph) addFunction(pkg *packages.Package, decl *ast.FuncDecl) {
	fn := pkg.TypesInfo.Defs[decl.Name].(*types.Func)
	sig := fn.Signature()
	s := &functionSummary{
		pkg: pkg, body: decl.Body, signature: sig,
		taintsResult: make([]flow, sig.Results().Len()),
		logsParam:    make(map[token.Position]flow),
	}
	g.functions[fn] = s
	g.ordered = append(g.ordered, s)
}

func (g *callGraph) interfaceTargets(recv types.Type, fn *types.Func) callResolution {
	key := interfaceMethod{recv, fn}
	if cached, ok := g.interfaces[key]; ok {
		return cached
	}
	iface := recv.Underlying().(*types.Interface)
	var resolution callResolution
	count := 0
	seen := make(map[*functionSummary]bool)
	for _, candidate := range g.concrete[fn.Name()] {
		var concrete types.Type = candidate
		if !types.Implements(concrete, iface) {
			concrete = types.NewPointer(candidate)
			if !types.Implements(concrete, iface) {
				continue
			}
		}
		count++
		if count > maxImplementations {
			resolution = callResolution{unresolved: "interface method has more than 32 concrete implementations"}
			break
		}
		method, _, _ := types.LookupFieldOrMethod(concrete, false, fn.Pkg(), fn.Name())
		if impl, ok := method.(*types.Func); ok {
			if target := g.functions[impl.Origin()]; target != nil && !seen[target] {
				resolution.targets = append(resolution.targets, target)
				seen[target] = true
			}
		}
	}
	g.interfaces[key] = resolution
	return resolution
}

func (s *scanner) resolution(c *ast.CallExpr) callResolution {
	if s.graph.localOnly {
		return callResolution{}
	}
	if found, ok := s.graph.calls[c]; ok {
		return found
	}
	var result callResolution
	fn := s.callee(c)
	_, selection := s.selection(c)
	switch {
	case selection != nil && selection.Kind() == types.FieldVal:
		if target := s.graph.blockDownloadTarget(selection); target != nil {
			result.targets = []*functionSummary{target}
		} else {
			result.unresolved = "call through a function-valued field"
		}
	case selection != nil && fn != nil && types.IsInterface(selection.Recv()):
		result = s.graph.interfaceTargets(selection.Recv(), fn)
	case fn != nil:
		if target := s.graph.functions[fn.Origin()]; target != nil {
			result.targets = []*functionSummary{target}
		}
	}
	s.graph.calls[c] = result
	return result
}

func (s *scanner) selection(c *ast.CallExpr) (*ast.SelectorExpr, *types.Selection) {
	sel, _ := ast.Unparen(c.Fun).(*ast.SelectorExpr)
	return sel, s.pkg.TypesInfo.Selections[sel]
}

func (s *scanner) actualInputs(c *ast.CallExpr) []flow {
	// Slot 1 is reserved for the receiver, including in method expressions.
	inputs := make([]flow, 2, 2+len(c.Args))
	args := c.Args
	if sel, selection := s.selection(c); selection != nil {
		switch selection.Kind() {
		case types.MethodVal:
			inputs[1] = s.expr(sel.X)
		case types.MethodExpr:
			if len(args) > 0 {
				inputs[1] = s.expr(args[0])
				args = args[1:]
			}
		}
	}
	if len(args) == 1 {
		if tuple, ok := s.pkg.TypesInfo.TypeOf(args[0]).(*types.Tuple); ok {
			for i := 0; i < tuple.Len(); i++ {
				inputs = append(inputs, s.component(args, i))
			}
			return inputs
		}
	}
	for _, arg := range args {
		inputs = append(inputs, s.expr(arg))
	}
	return inputs
}

func substitute(value flow, inputs []flow, sig *types.Signature, includeSources bool) flow {
	var result flow
	for slot, mask := range value {
		switch {
		case slot == 0:
			if includeSources {
				result = result.join(flow{0: mask})
			}
		case sig.Variadic() && slot == sig.Params().Len()+1:
			for i := slot; i < len(inputs); i++ {
				result = result.join(inputs[i].keep(mask))
			}
		case slot < len(inputs):
			result = result.join(inputs[slot].keep(mask))
		}
	}
	return result
}

func (s *scanner) call(c *ast.CallExpr, result int) flow {
	t := s.pkg.TypesInfo.TypeOf(c)
	if tuple, ok := t.(*types.Tuple); ok && result < tuple.Len() {
		t = tuple.At(result).Type()
	}
	if flowMask(t) == 0 {
		return nil
	}
	fn := s.callee(c)
	path := methodPath(fn)
	if strings.HasSuffix(path, "/internal/netguard") && fn.Name() == "ErrorClass" ||
		strings.HasSuffix(path, "/internal/publicerr") && fn.Name() == "Message" {
		return nil
	}
	if strings.HasSuffix(path, "/internal/clientkey") {
		// Preserve the original address-source rule for text from clientkey.
		return flow{0: addr}
	}

	inputs := s.actualInputs(c)
	targets := s.resolution(c).targets
	var f flow
	if bits := s.callSource(c, fn); bits != 0 {
		f = flow{0: bits}
	}
	switch {
	case strings.HasSuffix(path, "/internal/logaddr"):
		for _, input := range inputs {
			f = f.join(input.keep(request | upstream | payment))
		}
	case len(targets) == 0:
		for _, input := range inputs {
			f = f.join(input)
		}
	default:
		for _, callee := range targets {
			if result < len(callee.taintsResult) {
				f = f.join(substitute(callee.taintsResult[result], inputs, callee.signature, true))
			}
		}
	}
	return f.keep(flowMask(t))
}

func (f *functionSummary) scanner(g *callGraph) *scanner {
	s := &scanner{pkg: f.pkg, tainted: make(map[types.Object]flow), graph: g}
	if recv := f.signature.Recv(); recv != nil && flowMask(recv.Type()) != 0 {
		s.tainted[recv] = flow{1: flowMask(recv.Type())}
	}
	params := f.signature.Params()
	for i := 0; i < params.Len(); i++ {
		if p := params.At(i); flowMask(p.Type()) != 0 {
			s.tainted[p] = flow{i + 2: flowMask(p.Type())}
		}
	}
	s.propagate(f.body)
	return s
}

func (g *callGraph) summarize() {
	for changed := true; changed; {
		changed = false
		for _, f := range g.ordered {
			s := f.scanner(g)
			ast.Inspect(f.body, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.FuncLit:
					// Closure returns do not return from the enclosing function.
					ast.Inspect(n.Body, func(inner ast.Node) bool {
						if c, ok := inner.(*ast.CallExpr); ok {
							changed = s.summarizeLogs(f, c) || changed
						}
						return true
					})
					return false
				case *ast.ReturnStmt:
					for i, old := range f.taintsResult {
						value := s.component(n.Results, i)
						if len(n.Results) == 0 {
							value = s.tainted[f.signature.Results().At(i)]
						}
						merged := old.join(value)
						changed = !maps.Equal(old, merged) || changed
						f.taintsResult[i] = merged
					}
				case *ast.CallExpr:
					changed = s.summarizeLogs(f, n) || changed
				}
				return true
			})
		}
	}
}

func (s *scanner) summarizeLogs(f *functionSummary, c *ast.CallExpr) bool {
	changed := false
	s.logFlows(c, func(sink token.Position, value flow) {
		old := f.logsParam[sink]
		merged := old.join(value)
		changed = !maps.Equal(old, merged) || changed
		f.logsParam[sink] = merged
	})
	return changed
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
				finding := finding{pos: pos, msg: msg, sink: sink}
				if !seen[finding] {
					report.findings = append(report.findings, finding)
					seen[finding] = true
				}
			})
			return true
		})
	}
}
