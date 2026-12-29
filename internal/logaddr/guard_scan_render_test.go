package logaddr

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"
	"unicode/utf8"
)

// Whole values can reveal fields independently of the flow into an individual
// field. Apply this at rendering and boxing boundaries, so a read of a fixed
// field from the original record does not inherit the whole record's taint.
func (s *scanner) rendered(e ast.Expr, structured bool) flow {
	value := s.expr(e)
	t := s.pkg.TypesInfo.TypeOf(e)
	if s.graph.localOnly || t == nil {
		return value
	}
	if len(s.peerAddressFields(t)) != 0 {
		value = value.join(flow{0: peerAddr})
	}
	if structured {
		if method := logValueMethod(t); method != nil {
			if summary := s.graph.functions[method.Origin()]; summary != nil {
				return value.join(substitute(summary.taintsResult[0], []flow{nil, value}, summary.signature, true))
			}
		}
	}
	if pointer, ok := t.Underlying().(*types.Pointer); ok && !privateDiagnosticType(t) {
		switch pointer.Elem().Underlying().(type) {
		case *types.Struct, *types.Array:
			t = pointer.Elem()
		}
	}
	if rendersPrivateType(t) {
		value = value.join(flow{0: privateDiagnostic})
	}
	return value
}

func logValueMethod(t types.Type) *types.Func {
	obj, _, _ := types.LookupFieldOrMethod(t, false, nil, "LogValue")
	method, _ := obj.(*types.Func)
	if method != nil {
		sig := method.Signature()
		if sig.Params().Len() == 0 && sig.Results().Len() == 1 {
			path, name, pointer := namedType(sig.Results().At(0).Type())
			if path == "log/slog" && name == "Value" && !pointer {
				return method
			}
		}
	}
	return nil
}

func rendersPrivateType(t types.Type) bool {
	if privateDiagnosticType(t) {
		return true
	}
	switch u := t.Underlying().(type) {
	case *types.Struct:
		for i := 0; i < u.NumFields(); i++ {
			if rendersPrivateType(u.Field(i).Type()) {
				return true
			}
		}
	case *types.Array:
		return u.Len() != 0 && rendersPrivateType(u.Elem())
	}
	return false
}

func (s *scanner) assignedComponent(t types.Type, rhs []ast.Expr, i int) flow {
	if t != nil && types.IsInterface(t) && i < len(rhs) {
		if _, tuple := s.pkg.TypesInfo.TypeOf(rhs[i]).(*types.Tuple); !tuple {
			return s.rendered(rhs[i], true)
		}
	}
	return s.component(rhs, i)
}

func rendersArguments(path string, fn *types.Func) bool {
	switch path {
	case "fmt":
		switch fn.Name() {
		case "Sprint", "Sprintf", "Sprintln", "Errorf":
			return true
		}
	case "log/slog":
		switch fn.Name() {
		case "Any", "AnyValue", "Group", "GroupAttrs", "GroupValue":
			return true
		}
	}
	return false
}

func (s *scanner) renderedArguments(c *ast.CallExpr, fn *types.Func) flow {
	structured := methodPath(fn) == "log/slog"
	var typeOnly []bool
	if !structured && (fn.Name() == "Sprintf" || fn.Name() == "Errorf") && len(c.Args) > 0 && !c.Ellipsis.IsValid() {
		if format := s.pkg.TypesInfo.Types[c.Args[0]].Value; format != nil && format.Kind() == constant.String {
			typeOnly = typeOnlyFormatArgs(constant.StringVal(format), len(c.Args)-1)
		}
	}
	var f flow
	for i, arg := range c.Args {
		if i == 0 || typeOnly == nil || !typeOnly[i-1] {
			f = f.join(s.rendered(arg, structured))
		}
	}
	return f
}

// A constant sequential format can use an operand exclusively as a type.
// Keep every operand for formats with argument indices, dynamic widths,
// or mismatched arity, where the simple mapping below does not apply.
func typeOnlyFormatArgs(format string, nargs int) []bool {
	var typeOnly []bool
	for {
		_, rest, found := strings.Cut(format, "%")
		if !found {
			break
		}
		rest = strings.TrimLeft(rest, "+-# 0")
		rest = strings.TrimLeft(rest, "0123456789")
		if precision, ok := strings.CutPrefix(rest, "."); ok {
			rest = strings.TrimLeft(precision, "0123456789")
		}
		if rest == "" || rest[0] == '[' || rest[0] == '*' {
			return nil
		}
		verb, width := utf8.DecodeRuneInString(rest)
		format = rest[width:]
		if verb != '%' {
			typeOnly = append(typeOnly, verb == 'T')
		}
	}
	if len(typeOnly) != nargs {
		return nil
	}
	return typeOnly
}
