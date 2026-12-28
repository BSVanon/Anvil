package logaddr

import (
	"go/ast"
	"go/constant"
	"go/types"
	"strings"
)

// namedType returns the name after peeling a pointer and any aliases.
func namedType(t types.Type) (path, name string, pointer bool) {
	if t == nil {
		return "", "", false
	}
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		pointer = true
		t = types.Unalias(p.Elem())
	}
	if n, ok := t.(*types.Named); ok && n.Obj().Pkg() != nil {
		return n.Obj().Pkg().Path(), n.Obj().Name(), pointer
	}
	return "", "", pointer
}

func (s *scanner) fieldSource(e *ast.SelectorExpr) taint {
	if e.Sel.Name == "RemoteAddr" {
		return addr
	}
	path, name, _ := namedType(s.pkg.TypesInfo.TypeOf(e.X))
	switch {
	case path == "net/http" && name == "Request":
		switch e.Sel.Name {
		case "URL", "RequestURI", "Form", "PostForm", "MultipartForm", "Body":
			return request
		}
	case path == "net/http" && name == "Response" && e.Sel.Name == "Body":
		return upstream
	}
	if s.peerAddressField(e) {
		return peerAddr
	}
	return 0
}

func forbiddenLogType(t types.Type) bool {
	path, name, pointer := namedType(t)
	switch path {
	case "net/http":
		return name == "Request" || name == "Response" && pointer
	case "net/url":
		return name == "URL" || name == "Values" && !pointer
	}
	return false
}

func methodPath(fn *types.Func) string {
	if fn == nil || fn.Pkg() == nil {
		return ""
	}
	return fn.Pkg().Path()
}

func (s *scanner) callSource(c *ast.CallExpr, fn *types.Func) taint {
	if !s.graph.localOnly {
		if s.wrapsPeerRecord(c, fn) {
			return peerAddr
		}
		if src := paymentSource(fn); src != 0 {
			return src
		}
	}
	sel, ok := ast.Unparen(c.Fun).(*ast.SelectorExpr)
	if !ok {
		return 0
	}
	if sel.Sel.Name == "RemoteAddr" {
		return addr
	}
	if methodPath(fn) != "net/http" {
		return peerReadSource(fn)
	}
	_, recv, _ := namedType(s.pkg.TypesInfo.TypeOf(sel.X))
	if recv == "Request" {
		switch sel.Sel.Name {
		case "PathValue", "FormValue", "PostFormValue", "Referer", "MultipartReader", "FormFile":
			return request
		}
	}
	keyArg := 0
	if selection := s.pkg.TypesInfo.Selections[sel]; selection != nil && selection.Kind() == types.MethodExpr {
		keyArg = 1
	}
	if isHeaderRead(fn, sel.Sel.Name) && len(c.Args) > keyArg {
		if keyValue := s.pkg.TypesInfo.Types[c.Args[keyArg]].Value; keyValue != nil && keyValue.Kind() == constant.String {
			key := constant.StringVal(keyValue)
			switch key = strings.ToLower(key); {
			case addressHeaders[key]:
				return addr
			case key == "referer":
				return request
			case !s.graph.localOnly:
				switch key {
				case "x-bsv-beef", "x-bsv-sender", "x-bsv-nonce", "x-bsv-time", "x-bsv-vout":
					return payment
				}
			}
		}
	}
	return 0
}

// decode propagates taint to JSON output arguments, including aggregate fields.
func (s *scanner) decode(c *ast.CallExpr) bool {
	fn := s.callee(c)
	if methodPath(fn) != "encoding/json" {
		return s.peerDecode(c, fn)
	}
	switch {
	case fn.Name() == "Unmarshal" && len(c.Args) == 2:
		return s.mark(c.Args[1], s.expr(c.Args[0]))
	case fn.Name() == "Decode" && len(c.Args) == 1:
		if sel, ok := ast.Unparen(c.Fun).(*ast.SelectorExpr); ok {
			return s.mark(c.Args[0], s.expr(sel.X))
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
