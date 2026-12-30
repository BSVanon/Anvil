package logaddr

import (
	"go/ast"
	"go/types"
	"strings"
)

// The gossip manager stores OnEnvelope in a function field and calls it
// after admitting a decoded wire envelope. Track the parameter at this
// specific binding, including the immediately called factory used by the
// daemon to initialize its first-receive state.
func (s *scanner) markMeshEnvelopeCallback(config *ast.CompositeLit) bool {
	if s.graph.localOnly {
		return false
	}
	path, name, _ := namedType(s.pkg.TypesInfo.TypeOf(config))
	if !strings.HasSuffix(path, "/internal/gossip") || name != "ManagerConfig" {
		return false
	}
	for _, element := range config.Elts {
		entry, ok := element.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, ok := entry.Key.(*ast.Ident)
		if !ok || key.Name != "OnEnvelope" {
			continue
		}
		switch value := ast.Unparen(entry.Value).(type) {
		case *ast.FuncLit:
			return s.markMeshEnvelopeParameter(value)
		case *ast.CallExpr:
			factory, _ := ast.Unparen(value.Fun).(*ast.FuncLit)
			if factory != nil {
				return s.markMeshEnvelopeFactory(factory)
			}
		}
	}
	return false
}

func (s *scanner) markMeshEnvelopeFactory(factory *ast.FuncLit) bool {
	changed := false
	ast.Inspect(factory.Body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.ReturnStmt:
			if len(node.Results) == 1 {
				callback, _ := ast.Unparen(node.Results[0]).(*ast.FuncLit)
				changed = s.markMeshEnvelopeParameter(callback) || changed
			}
			return false
		}
		return true
	})
	return changed
}

func (s *scanner) markMeshEnvelopeParameter(callback *ast.FuncLit) bool {
	if callback == nil || len(callback.Type.Params.List) != 1 {
		return false
	}
	signature, _ := s.pkg.TypesInfo.TypeOf(callback).(*types.Signature)
	if signature == nil || signature.Params().Len() != 1 {
		return false
	}
	path, name, pointer := namedType(signature.Params().At(0).Type())
	params := callback.Type.Params.List[0].Names
	if len(params) == 1 && pointer && name == "Envelope" && strings.HasSuffix(path, "/internal/envelope") {
		return s.mark(params[0], flow{0: request})
	}
	return false
}
