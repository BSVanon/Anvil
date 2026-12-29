package publicerr

import (
	"go/ast"
	"go/token"
)

type constantDefinition struct {
	pkg     string
	pkgName string
	name    string
	value   ast.Expr
}

func collectPackageConstants(sources []scannedSource, catalog *scanCatalog) {
	var definitions []constantDefinition
	for _, source := range sources {
		catalog.imports = source.imports
		for _, decl := range source.file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			definitions = append(definitions, constantDefinitions(source.pkg, source.file.Name.Name, gen)...)
		}
	}
	for changed := true; changed; {
		changed = false
		for _, definition := range definitions {
			if catalog.packageConstants[definition.pkg][definition.name] ||
				!constantStringExpr(definition.value, definition.pkg, nil, catalog) {
				continue
			}
			if catalog.packageConstants[definition.pkg] == nil {
				catalog.packageConstants[definition.pkg] = make(map[string]bool)
			}
			if catalog.packageNameConstants[definition.pkgName] == nil {
				catalog.packageNameConstants[definition.pkgName] = make(map[string]bool)
			}
			catalog.packageConstants[definition.pkg][definition.name] = true
			catalog.packageNameConstants[definition.pkgName][definition.name] = true
			changed = true
		}
	}
}

func constantDefinitions(pkg, pkgName string, gen *ast.GenDecl) []constantDefinition {
	var definitions []constantDefinition
	var previous []ast.Expr
	for _, spec := range gen.Specs {
		value, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		values := value.Values
		if len(values) == 0 {
			values = previous
		} else {
			previous = values
		}
		for i, name := range value.Names {
			if i >= len(values) {
				continue
			}
			definitions = append(definitions, constantDefinition{
				pkg: pkg, pkgName: pkgName, name: name.Name, value: values[i],
			})
		}
	}
	return definitions
}

func functionConstants(pkg string, fn *ast.FuncDecl, catalog *scanCatalog) map[string]bool {
	definitions := make(map[string]ast.Expr)
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		if _, nested := node.(*ast.FuncLit); nested {
			return false
		}
		gen, ok := node.(*ast.GenDecl)
		if !ok || gen.Tok != token.CONST {
			return true
		}
		for _, definition := range constantDefinitions(pkg, "", gen) {
			definitions[definition.name] = definition.value
		}
		return false
	})
	constants := make(map[string]bool)
	for changed := true; changed; {
		changed = false
		for name, value := range definitions {
			if !constants[name] && constantStringExpr(value, pkg, constants, catalog) {
				constants[name] = true
				changed = true
			}
		}
	}
	return constants
}

func constantStringExpr(expr ast.Expr, pkg string, local map[string]bool, catalog *scanCatalog) bool {
	switch expr := expr.(type) {
	case *ast.BasicLit:
		return expr.Kind == token.STRING
	case *ast.ParenExpr:
		return constantStringExpr(expr.X, pkg, local, catalog)
	case *ast.BinaryExpr:
		return expr.Op == token.ADD && constantStringExpr(expr.X, pkg, local, catalog) &&
			constantStringExpr(expr.Y, pkg, local, catalog)
	case *ast.Ident:
		return local[expr.Name] || catalog.packageConstants[pkg][expr.Name]
	case *ast.SelectorExpr:
		base, ok := expr.X.(*ast.Ident)
		return ok && catalog.packageNameConstants[base.Name][expr.Sel.Name]
	default:
		return false
	}
}

func checkBRC121Wording(pkg string, fn *ast.FuncDecl, constants map[string]bool, catalog *scanCatalog, add func(ast.Expr)) {
	fixed := func(expr ast.Expr) bool { return constantStringExpr(expr, pkg, constants, catalog) }
	results := make(map[*ast.Object]bool)
	if fn.Type.Results != nil {
		for _, field := range fn.Type.Results.List {
			for _, name := range field.Names {
				results[name.Obj] = true
			}
		}
	}
	var assignments []ast.Expr
	bareReturn := false
	ast.Inspect(fn.Body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			bareReturn = bareReturn || len(n.Results) == 0
			for _, result := range n.Results {
				if !fixed(result) {
					add(result)
				}
			}
		case *ast.AssignStmt:
			for i, target := range n.Lhs {
				id, ok := target.(*ast.Ident)
				if !ok || id.Obj == nil || !results[id.Obj] || len(n.Rhs) == 0 {
					continue
				}
				if len(n.Rhs) == 1 && len(n.Lhs) > 1 {
					assignments = append(assignments, n.Rhs[0])
				} else if i < len(n.Rhs) && ((n.Tok != token.ASSIGN && n.Tok != token.DEFINE) || !fixed(n.Rhs[i])) {
					assignments = append(assignments, n.Rhs[i])
				}
			}
		}
		return true
	})
	if bareReturn {
		for _, assignment := range assignments {
			add(assignment)
		}
	}
}

func invalidPublicErrNew(pkg string, call *ast.CallExpr, local map[string]bool, catalog *scanCatalog) bool {
	name, packageName := callName(call.Fun, catalog)
	return name == "New" && packageName == "publicerr" && len(call.Args) == 1 &&
		!constantStringExpr(call.Args[0], pkg, local, catalog)
}

func unsafePackagePublicErrNewSites(source scannedSource, catalog *scanCatalog) []ast.Expr {
	var sites []ast.Expr
	for _, decl := range source.file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		ast.Inspect(gen, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if ok && invalidPublicErrNew(source.pkg, call, nil, catalog) {
				sites = append(sites, call.Args[0])
			}
			return true
		})
	}
	return sites
}

func trackResponseEncoders(lhs, rhs []ast.Expr, writers, encoders map[string]bool, catalog *scanCatalog) {
	for i, target := range lhs {
		name, ok := target.(*ast.Ident)
		if !ok || i >= len(rhs) {
			continue
		}
		if isResponseEncoderConstructor(rhs[i], writers, catalog) {
			encoders[name.Name] = true
		} else {
			delete(encoders, name.Name)
		}
	}
}

func isResponseEncoderConstructor(expr ast.Expr, writers map[string]bool, catalog *scanCatalog) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 || !isWriter(call.Args[0], writers) {
		return false
	}
	name, pkg := callName(call.Fun, catalog)
	return name == "NewEncoder" && pkg == "json"
}

func storedAssignmentValues(lhs, rhs []ast.Expr, tainted map[string]bool, catalog *scanCatalog) []ast.Expr {
	var values []ast.Expr
	for i, target := range lhs {
		if i >= len(rhs) || !storedTarget(target) || !errorBodyExpr(rhs[i], tainted, catalog) {
			continue
		}
		values = append(values, rhs[i])
	}
	return values
}

func storedTarget(expr ast.Expr) bool {
	switch expr.(type) {
	case *ast.SelectorExpr, *ast.IndexExpr:
		return true
	default:
		return false
	}
}

func storedCompositeValues(literal *ast.CompositeLit, tainted map[string]bool, catalog *scanCatalog) []ast.Expr {
	var values []ast.Expr
	for _, element := range literal.Elts {
		value := ast.Expr(element)
		if keyed, ok := element.(*ast.KeyValueExpr); ok {
			value = keyed.Value
		}
		if errorBodyExpr(value, tainted, catalog) {
			values = append(values, value)
		}
	}
	return values
}

func appendedErrorValues(call *ast.CallExpr, tainted map[string]bool, catalog *scanCatalog) []ast.Expr {
	name, _ := callName(call.Fun, catalog)
	if name != "append" {
		return nil
	}
	var values []ast.Expr
	for _, value := range call.Args[1:] {
		if errorBodyExpr(value, tainted, catalog) {
			values = append(values, value)
		}
	}
	return values
}
