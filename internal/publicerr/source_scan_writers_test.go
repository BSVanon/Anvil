package publicerr

import (
	"go/ast"
	"go/token"
	"strconv"
	"strings"
)

func responseMessages(call *ast.CallExpr, writers, encoders map[string]bool, catalog *scanCatalog) []ast.Expr {
	name, packageName := callName(call.Fun, catalog)
	if name == "Error" && packageName == "http" && len(call.Args) > 1 && isWriter(call.Args[0], writers) {
		return []ast.Expr{call.Args[1]}
	}
	if name == "Write" && len(call.Args) > 0 {
		if selector, ok := call.Fun.(*ast.SelectorExpr); ok && isWriter(selector.X, writers) {
			return []ast.Expr{call.Args[0]}
		}
	}
	if packageName == "io" && name == "WriteString" && len(call.Args) > 1 && isWriter(call.Args[0], writers) {
		return []ast.Expr{call.Args[1]}
	}
	if packageName == "fmt" && strings.HasPrefix(name, "Fprint") && len(call.Args) > 1 && isWriter(call.Args[0], writers) {
		if name == "Fprintf" {
			if len(call.Args) > 2 && formatUsesErrorVerb(call.Args[1]) {
				return call.Args[2:]
			}
			return nil
		}
		return call.Args[1:]
	}
	if name == "Encode" && len(call.Args) > 0 && encoderUsesWriter(call.Fun, writers, encoders) {
		return call.Args
	}
	if websocketPayload := websocketMessage(call); websocketPayload != nil {
		return []ast.Expr{websocketPayload}
	}
	for _, helper := range catalog.responseHelpers[name] {
		if len(call.Args) != helper.argCount || !helperWriterMatches(call.Args, helper, writers) {
			continue
		}
		var messages []ast.Expr
		for i := range helper.messageArgs {
			messages = append(messages, call.Args[i])
		}
		return messages
	}
	return nil
}

func isWriter(expr ast.Expr, writers map[string]bool) bool {
	ident, ok := expr.(*ast.Ident)
	return ok && writers[ident.Name]
}

func helperWriterMatches(args []ast.Expr, helper *responseHelper, writers map[string]bool) bool {
	for index := range helper.writerArgs {
		if index >= len(args) || !isWriter(args[index], writers) {
			return false
		}
	}
	return true
}

func encoderUsesWriter(fun ast.Expr, writers, encoders map[string]bool) bool {
	selector, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	if encoder, ok := selector.X.(*ast.Ident); ok && encoders[encoder.Name] {
		return true
	}
	constructor, ok := selector.X.(*ast.CallExpr)
	if !ok || len(constructor.Args) != 1 || !isWriter(constructor.Args[0], writers) {
		return false
	}
	name, pkg := callName(constructor.Fun, nil)
	return name == "NewEncoder" && pkg == "json"
}

func websocketMessage(call *ast.CallExpr) ast.Expr {
	name, _ := callName(call.Fun, nil)
	switch name {
	case "WriteMessage", "WriteControl":
		if len(call.Args) > 1 {
			return call.Args[1]
		}
	case "WriteJSON":
		if len(call.Args) > 0 {
			return call.Args[0]
		}
	case "Send":
		selector, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || len(call.Args) < 2 {
			return nil
		}
		message, ok := selector.X.(*ast.SelectorExpr)
		if !ok {
			return nil
		}
		pkg, pkgOK := message.X.(*ast.Ident)
		if pkgOK && pkg.Name == "websocket" && message.Sel.Name == "Message" {
			return call.Args[1]
		}
	}
	return nil
}

func constructorMessage(pkg string, call *ast.CallExpr) (ast.Expr, bool) {
	if pkg != "api" {
		return nil, false
	}
	name, _ := callName(call.Fun, nil)
	messageArg, known := map[string]int{
		"errPaymentMalformed":       0,
		"directPaymentUnverifiable": 0,
	}[name]
	if !known || len(call.Args) <= messageArg {
		return nil, false
	}
	return call.Args[messageArg], true
}

// BRC-121 wording now lives at the code-to-description boundary. The
// constructors accept private causes, while both results here must be fixed.
func isBRC121Wording(pkg string, fn *ast.FuncDecl) bool {
	if pkg != "api" || fn.Name.Name != "wording" || fn.Recv == nil || len(fn.Recv.List) != 1 {
		return false
	}
	ptr, ok := fn.Recv.List[0].Type.(*ast.StarExpr)
	if !ok {
		return false
	}
	recv, ok := ptr.X.(*ast.Ident)
	return ok && recv.Name == "brc121Refusal"
}

func refusalLiteralMessage(pkg string, literal *ast.CompositeLit) (ast.Expr, bool) {
	if pkg != "api" {
		return nil, false
	}
	typeName, ok := literal.Type.(*ast.Ident)
	if !ok || (typeName.Name != "paymentRefusal") {
		return nil, false
	}
	for _, elt := range literal.Elts {
		field, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		name, ok := field.Key.(*ast.Ident)
		if ok && name.Name == "msg" {
			return field.Value, true
		}
	}
	return nil, false
}

func callName(fun ast.Expr, catalog *scanCatalog) (name, packageName string) {
	switch fun := fun.(type) {
	case *ast.Ident:
		return fun.Name, ""
	case *ast.SelectorExpr:
		if pkg, ok := fun.X.(*ast.Ident); ok {
			if catalog != nil && catalog.imports[pkg.Name] != "" {
				return fun.Sel.Name, catalog.imports[pkg.Name]
			}
			return fun.Sel.Name, pkg.Name
		}
		return fun.Sel.Name, ""
	default:
		return "", ""
	}
}

// errorTextFreeCalls are calls whose result cannot carry error text. Every
// other call propagates error taint through both receiver and arguments.
var errorTextFreeCalls = map[string]string{
	"publicerr.Message": "returns a declared public message or fixed fallback",
	"errors.Is":         "returns only whether an error matches a target",
	"errors.As":         "returns only whether an error matches a target",
	"len":               "returns only a collection length",
}

func callCannotCarryErrorText(name, pkg string) bool {
	key := name
	if pkg != "" {
		key = pkg + "." + name
	}
	_, ok := errorTextFreeCalls[key]
	return ok
}

func errorBodyExpr(expr ast.Expr, tainted map[string]bool, catalog *scanCatalog) bool {
	switch expr := expr.(type) {
	case *ast.Ident:
		if value, known := tainted[expr.Name]; known {
			return value
		}
		return errorLikeName(expr.Name)
	case *ast.BasicLit:
		return false
	case *ast.ParenExpr:
		return errorBodyExpr(expr.X, tainted, catalog)
	case *ast.BinaryExpr:
		return expr.Op == token.ADD &&
			(errorBodyExpr(expr.X, tainted, catalog) || errorBodyExpr(expr.Y, tainted, catalog))
	case *ast.UnaryExpr:
		return errorBodyExpr(expr.X, tainted, catalog)
	case *ast.SelectorExpr:
		if base, ok := expr.X.(*ast.Ident); ok {
			return tainted[base.Name+"."+expr.Sel.Name]
		}
		return false
	case *ast.KeyValueExpr:
		return errorBodyExpr(expr.Value, tainted, catalog)
	case *ast.IndexExpr:
		return errorBodyExpr(expr.X, tainted, catalog) || errorBodyExpr(expr.Index, tainted, catalog)
	case *ast.CompositeLit:
		for _, elt := range expr.Elts {
			if value, ok := elt.(ast.Expr); ok && errorBodyExpr(value, tainted, catalog) {
				return true
			}
		}
	case *ast.CallExpr:
		name, pkg := callName(expr.Fun, catalog)
		if name == "Error" && len(expr.Args) == 0 {
			return true
		}
		if callCannotCarryErrorText(name, pkg) {
			return false
		}
		if returns := catalog.taintedReturns[name]; len(returns) != 0 {
			return true
		}
		if selector, ok := expr.Fun.(*ast.SelectorExpr); ok && errorCallInput(selector.X, tainted, catalog) {
			return true
		}
		for _, arg := range expr.Args {
			if errorCallInput(arg, tainted, catalog) {
				return true
			}
		}
	}
	return false
}

func errorCallInput(expr ast.Expr, tainted map[string]bool, catalog *scanCatalog) bool {
	if errorBodyExpr(expr, tainted, catalog) {
		return true
	}
	ident, ok := expr.(*ast.Ident)
	return ok && errorLikeName(ident.Name)
}

func isTypeConversion(fun ast.Expr) bool {
	switch fun := fun.(type) {
	case *ast.ArrayType, *ast.MapType, *ast.StructType, *ast.InterfaceType:
		return true
	case *ast.Ident:
		switch fun.Name {
		case "string", "bytes", "rune":
			return true
		}
	}
	return false
}

func errorLikeName(name string) bool {
	return name == "err" || strings.HasSuffix(name, "Err") || strings.HasSuffix(name, "err")
}

func formatUsesErrorVerb(expr ast.Expr) bool {
	lit, ok := expr.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return false
	}
	format, err := strconv.Unquote(lit.Value)
	if err != nil {
		return false
	}
	for i := 0; i < len(format); i++ {
		if format[i] != '%' || i+1 >= len(format) {
			continue
		}
		i++
		if format[i] == '%' {
			continue
		}
		for i < len(format) && strings.ContainsRune("#+- 0.123456789[]", rune(format[i])) {
			i++
		}
		if i < len(format) && strings.ContainsRune("vsw", rune(format[i])) {
			return true
		}
	}
	return false
}
