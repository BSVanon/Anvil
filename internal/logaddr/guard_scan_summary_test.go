package logaddr

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"slices"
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
const unresolvedFunctionField = "call through a function-valued field"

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
	localOnly   bool
	functions   map[*types.Func]*functionSummary
	ordered     []*functionSummary
	concrete    map[string][]*types.Named
	calls       map[*ast.CallExpr]callResolution
	interfaces  map[interfaceMethod]callResolution
	writers     map[*types.Var][]writerArgument
	logBindings map[*types.Var][]logBinding
	boundLogs   map[*types.Var]boundLogCall
	logClosures []*functionSummary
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
			result.unresolved = unresolvedFunctionField
		}
	case selection != nil && fn != nil && types.IsInterface(selection.Recv()):
		result = s.graph.interfaceTargets(selection.Recv(), fn)
	case fn != nil:
		if target := s.graph.functions[fn.Origin()]; target != nil {
			result.targets = []*functionSummary{target}
		}
	default:
		result.unresolved = s.unresolvedFunctionValue(c)
	}
	s.graph.calls[c] = result
	return result
}

func (s *scanner) unresolvedFunctionValue(c *ast.CallExpr) string {
	// A well-typed call with a value in function position is an invocation.
	// Builtins and type conversions have their own go/types modes.
	if !s.pkg.TypesInfo.Types[c.Fun].IsValue() {
		return ""
	}
	if _, literal := ast.Unparen(c.Fun).(*ast.FuncLit); literal || !s.boundLogCall(c).unresolved {
		return ""
	}
	if v, ok := functionObject(s.pkg.TypesInfo, c.Fun).(*types.Var); ok && v.Kind() == types.ParamVar {
		return "call through a function parameter"
	}
	return "call through a function value with an unknown binding"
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
	if (strings.HasSuffix(path, "/internal/netguard") || strings.HasSuffix(path, "/internal/errclass")) && fn.Name() == "ErrorClass" ||
		strings.HasSuffix(path, "/internal/publicerr") && fn.Name() == "Message" ||
		strings.HasSuffix(path, "/internal/errclass") && fn.Name() == "Reason" {
		return nil
	}
	if strings.HasSuffix(path, "/internal/clientkey") {
		// Key passes a non-IP string through. Address redaction downstream
		// cannot clear request, upstream or diagnostic text in that string.
		f := flow{0: addr}
		if fn.Name() == "Key" && len(c.Args) == 1 {
			f = f.join(s.expr(c.Args[0]))
		}
		return f.keep(flowMask(t))
	}

	if rendersArguments(path, fn) {
		f := s.renderedArguments(c, fn)
		if !s.graph.localOnly && privateDiagnosticType(t) {
			f = f.join(flow{0: privateDiagnostic})
		}
		return f.keep(flowMask(t))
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
			f = f.join(input.keep(allTaint &^ (addr | peerAddr)))
		}
	case strings.HasSuffix(path, "/cmd/anvil") && fn.Name() == "gaspLogPeer" && fn.Signature().Recv() == nil && len(c.Args) == 1:
		// This helper emits only the parsed peer authority or an empty string.
		f = f.join(inputs[2].keep(allTaint &^ peerAddr))
	case path == "net/http" && fn.Name() == "WithContext":
		// The request copy preserves its fields. A diagnostic stored in the
		// replacement context does not become a value in those fields.
		f = f.join(inputs[1]).join(inputs[2].keep(allTaint &^ privateDiagnostic))
	case s.pkg.TypesInfo.Types[c.Fun].IsType() && types.IsInterface(t) && len(c.Args) == 1:
		f = f.join(s.rendered(c.Args[0], true))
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
	if !s.graph.localOnly && privateDiagnosticType(t) {
		f = f.join(flow{0: privateDiagnostic})
	}
	return f.keep(flowMask(t))
}

func (f *functionSummary) scanner(g *callGraph) *scanner {
	s := &scanner{pkg: f.pkg, tainted: make(map[types.Object]flow), graph: g, scope: f}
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
	functions := slices.Concat(g.ordered, g.logClosures)
	for changed := true; changed; {
		changed = false
		for _, f := range functions {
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
						value := s.assignedComponent(f.signature.Results().At(i).Type(), n.Results, i)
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
	merge := func(target *functionSummary, sink token.Position, value flow) {
		old := target.logsParam[sink]
		merged := old.join(value)
		changed = !maps.Equal(old, merged) || changed
		target.logsParam[sink] = merged
	}
	s.logFlows(c, func(sink token.Position, value flow) {
		merge(f, sink, value)
	}, merge)
	return changed
}
