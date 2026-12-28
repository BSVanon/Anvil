package publicerr

import (
	"go/ast"
	"go/token"
	"strconv"
)

type responseHelper struct {
	argCount    int
	writerArgs  map[int]bool
	paramNames  map[int]string
	messageArgs map[int]bool
	fn          *ast.FuncDecl
	imports     map[string]string
}

type scanCatalog struct {
	responseHelpers      map[string][]*responseHelper
	taintedReturns       map[string]map[int]bool
	packageConstants     map[string]map[string]bool
	packageNameConstants map[string]map[string]bool
	imports              map[string]string
}

func buildScanCatalog(sources []scannedSource) *scanCatalog {
	catalog := &scanCatalog{
		responseHelpers:      make(map[string][]*responseHelper),
		taintedReturns:       make(map[string]map[int]bool),
		packageConstants:     make(map[string]map[string]bool),
		packageNameConstants: make(map[string]map[string]bool),
	}
	collectPackageConstants(sources, catalog)
	type sourcedFunction struct {
		fn      *ast.FuncDecl
		imports map[string]string
	}
	var funcs []sourcedFunction
	for _, source := range sources {
		catalog.imports = source.imports
		for _, decl := range source.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			funcs = append(funcs, sourcedFunction{fn: fn, imports: source.imports})
			if helper, ok := responseHelperFor(fn, catalog); ok {
				helper.imports = source.imports
				catalog.responseHelpers[fn.Name.Name] = append(catalog.responseHelpers[fn.Name.Name], helper)
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, sourced := range funcs {
			catalog.imports = sourced.imports
			for index := range taintedReturnPositions(sourced.fn, catalog) {
				if catalog.taintedReturns[sourced.fn.Name.Name] == nil {
					catalog.taintedReturns[sourced.fn.Name.Name] = make(map[int]bool)
				}
				if !catalog.taintedReturns[sourced.fn.Name.Name][index] {
					catalog.taintedReturns[sourced.fn.Name.Name][index] = true
					changed = true
				}
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, helpers := range catalog.responseHelpers {
			for _, helper := range helpers {
				catalog.imports = helper.imports
				for index, name := range helper.paramNames {
					if helper.writerArgs[index] || name == "" || helper.messageArgs[index] {
						continue
					}
					if parameterReachesResponse(helper.fn, name, catalog) {
						helper.messageArgs[index] = true
						changed = true
					}
				}
			}
		}
	}
	return catalog
}

func responseHelperFor(fn *ast.FuncDecl, catalog *scanCatalog) (*responseHelper, bool) {
	helper := &responseHelper{
		writerArgs:  make(map[int]bool),
		paramNames:  make(map[int]string),
		messageArgs: make(map[int]bool),
		fn:          fn,
	}
	if fn.Type.Params == nil {
		return helper, false
	}
	for _, field := range fn.Type.Params.List {
		count := len(field.Names)
		if count == 0 {
			count = 1
		}
		for i := 0; i < count; i++ {
			if len(field.Names) != 0 {
				helper.paramNames[helper.argCount] = field.Names[i].Name
			}
			if isResponseWriterType(field.Type, catalog) {
				helper.writerArgs[helper.argCount] = true
			}
			helper.argCount++
		}
	}
	return helper, len(helper.writerArgs) != 0
}

func isResponseWriterType(expr ast.Expr, catalog *scanCatalog) bool {
	selector, ok := expr.(*ast.SelectorExpr)
	if !ok || selector.Sel.Name != "ResponseWriter" {
		return false
	}
	pkg, ok := selector.X.(*ast.Ident)
	return ok && catalog.imports[pkg.Name] == "http"
}

func responseWriterNames(fn *ast.FuncDecl, catalog *scanCatalog) map[string]bool {
	names := make(map[string]bool)
	if fn.Type.Params == nil {
		return names
	}
	for _, field := range fn.Type.Params.List {
		if !isResponseWriterType(field.Type, catalog) {
			continue
		}
		for _, name := range field.Names {
			names[name.Name] = true
		}
	}
	return names
}

func taintedReturnPositions(fn *ast.FuncDecl, catalog *scanCatalog) map[int]bool {
	tainted := make(map[string]bool)
	returns := make(map[int]bool)
	namedResults := make(map[int]string)
	stringResults := make(map[int]bool)
	if fn.Type.Results != nil {
		index := 0
		for _, field := range fn.Type.Results.List {
			count := len(field.Names)
			if count == 0 {
				count = 1
			}
			for i := 0; i < count; i++ {
				if ident, ok := field.Type.(*ast.Ident); ok && ident.Name == "string" {
					stringResults[index] = true
				}
				if len(field.Names) != 0 {
					namedResults[index] = field.Names[i].Name
				}
				index++
			}
		}
	}
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			assignTaint(n.Lhs, n.Rhs, tainted, catalog)
		case *ast.DeclStmt:
			decl, ok := n.Decl.(*ast.GenDecl)
			if !ok {
				return true
			}
			for _, spec := range decl.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				lhs := make([]ast.Expr, len(value.Names))
				for i, name := range value.Names {
					lhs[i] = name
				}
				assignTaint(lhs, value.Values, tainted, catalog)
			}
		case *ast.ReturnStmt:
			if len(n.Results) == 0 {
				for index, name := range namedResults {
					if stringResults[index] && (tainted[name] || errorLikeName(name)) {
						returns[index] = true
					}
				}
				return true
			}
			for i, result := range n.Results {
				if stringResults[i] && errorBodyExpr(result, tainted, catalog) {
					returns[i] = true
				}
			}
		}
		return true
	})
	return returns
}

func parameterReachesResponse(fn *ast.FuncDecl, name string, catalog *scanCatalog) bool {
	tainted := map[string]bool{name: true}
	writers := responseWriterNames(fn, catalog)
	encoders := make(map[string]bool)
	reaches := false
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		if reaches {
			return false
		}
		switch n := node.(type) {
		case *ast.AssignStmt:
			assignTaint(n.Lhs, n.Rhs, tainted, catalog)
			trackResponseEncoders(n.Lhs, n.Rhs, writers, encoders, catalog)
		case *ast.DeclStmt:
			decl, ok := n.Decl.(*ast.GenDecl)
			if !ok {
				return true
			}
			for _, spec := range decl.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				lhs := make([]ast.Expr, len(value.Names))
				for i, valueName := range value.Names {
					lhs[i] = valueName
				}
				assignTaint(lhs, value.Values, tainted, catalog)
				trackResponseEncoders(lhs, value.Values, writers, encoders, catalog)
			}
		case *ast.CallExpr:
			for _, message := range responseMessages(n, writers, encoders, catalog) {
				if errorBodyExpr(message, tainted, catalog) {
					reaches = true
					return false
				}
			}
		}
		return true
	})
	return reaches
}

func unsafePublicMessageSites(pkg string, fn *ast.FuncDecl, catalog *scanCatalog) []ast.Expr {
	tainted := functionParameterTaint(fn)
	writers := responseWriterNames(fn, catalog)
	encoders := make(map[string]bool)
	localConstants := functionConstants(pkg, fn, catalog)
	seen := map[token.Pos]bool{}
	var sites []ast.Expr
	add := func(expr ast.Expr) {
		if expr != nil && !seen[expr.Pos()] {
			seen[expr.Pos()] = true
			sites = append(sites, expr)
		}
	}
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.ReturnStmt:
			if isBRC121Wording(pkg, fn) {
				for _, result := range n.Results {
					if !constantStringExpr(result, pkg, localConstants, catalog) {
						add(result)
					}
				}
			}
		case *ast.AssignStmt:
			for _, value := range storedAssignmentValues(n.Lhs, n.Rhs, tainted, catalog) {
				add(value)
			}
			assignTaint(n.Lhs, n.Rhs, tainted, catalog)
			trackResponseEncoders(n.Lhs, n.Rhs, writers, encoders, catalog)
		case *ast.DeclStmt:
			decl, ok := n.Decl.(*ast.GenDecl)
			if !ok {
				return true
			}
			for _, spec := range decl.Specs {
				value, ok := spec.(*ast.ValueSpec)
				if !ok {
					continue
				}
				lhs := make([]ast.Expr, len(value.Names))
				for i, name := range value.Names {
					lhs[i] = name
				}
				assignTaint(lhs, value.Values, tainted, catalog)
				trackResponseEncoders(lhs, value.Values, writers, encoders, catalog)
			}
		case *ast.CallExpr:
			for _, message := range responseMessages(n, writers, encoders, catalog) {
				if errorBodyExpr(message, tainted, catalog) {
					add(message)
				}
			}
			if invalidPublicErrNew(pkg, n, localConstants, catalog) {
				add(n.Args[0])
			}
			for _, value := range appendedErrorValues(n, tainted, catalog) {
				add(value)
			}
			if message, ok := constructorMessage(pkg, n); ok && errorBodyExpr(message, tainted, catalog) {
				add(message)
			}
		case *ast.CompositeLit:
			for _, value := range storedCompositeValues(n, tainted, catalog) {
				add(value)
			}
			if message, ok := refusalLiteralMessage(pkg, n); ok && errorBodyExpr(message, tainted, catalog) {
				add(message)
			}
		}
		return true
	})
	return sites
}

func functionParameterTaint(fn *ast.FuncDecl) map[string]bool {
	tainted := make(map[string]bool)
	if fn.Type.Params == nil {
		return tainted
	}
	for _, field := range fn.Type.Params.List {
		for _, name := range field.Names {
			tainted[name.Name] = false
		}
	}
	return tainted
}

func assignTaint(lhs, rhs []ast.Expr, tainted map[string]bool, catalog *scanCatalog) {
	if len(rhs) == 1 && len(lhs) > 1 {
		if call, ok := rhs[0].(*ast.CallExpr); ok {
			name, _ := callName(call.Fun, catalog)
			for i, target := range lhs {
				setTainted(target, catalog.taintedReturns[name][i], tainted)
			}
			return
		}
	}
	for i, target := range lhs {
		if i < len(rhs) {
			value := errorBodyExpr(rhs[i], tainted, catalog)
			setTainted(target, value, tainted)
			if value {
				setCompositeFieldTaint(target, rhs[i], tainted, catalog)
			}
		}
	}
}

func setCompositeFieldTaint(lhs, rhs ast.Expr, tainted map[string]bool, catalog *scanCatalog) {
	name, ok := lhs.(*ast.Ident)
	if !ok {
		return
	}
	if unary, ok := rhs.(*ast.UnaryExpr); ok {
		rhs = unary.X
	}
	literal, ok := rhs.(*ast.CompositeLit)
	if !ok {
		return
	}
	for _, elt := range literal.Elts {
		field, ok := elt.(*ast.KeyValueExpr)
		if !ok || !errorBodyExpr(field.Value, tainted, catalog) {
			continue
		}
		switch key := field.Key.(type) {
		case *ast.Ident:
			tainted[name.Name+"."+key.Name] = true
		case *ast.BasicLit:
			if value, err := strconv.Unquote(key.Value); err == nil {
				tainted[name.Name+"."+value] = true
			}
		}
	}
}

func setTainted(lhs ast.Expr, value bool, tainted map[string]bool) {
	if !value {
		return
	}
	switch lhs := lhs.(type) {
	case *ast.Ident:
		tainted[lhs.Name] = true
	case *ast.SelectorExpr:
		if ident, ok := lhs.X.(*ast.Ident); ok {
			tainted[ident.Name] = true
		}
	}
}
