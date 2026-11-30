package gossip

import (
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

func TestEveryNetworkWriteIsPolicyGatedOrControl(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	violations, err := scanRawPeerWrites(root, "./...")
	if err != nil {
		t.Fatal(err)
	}
	for _, violation := range violations {
		t.Errorf("%s selector bypasses the two peer sinks at %s", violation.kind, violation.position)
	}
}

func TestWriteScannerRejectsBypassFixtures(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		pattern string
	}{
		{"package-level method expression", "./internal/gossip/testdata/raw_method_expression"},
		{"auth transport interface dispatch", "./internal/gossip/testdata/interface_send"},
		{"locally declared interface dispatch", "./internal/gossip/testdata/local_interface_send"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			violations, err := scanRawPeerWrites(root, tc.pattern)
			if err != nil {
				t.Fatal(err)
			}
			if len(violations) == 0 || violations[0].kind != "transport.Send" {
				t.Fatalf("violations = %+v, want transport.Send", violations)
			}
		})
	}
}

type rawWriteViolation struct {
	kind     string
	position token.Position
}

func scanRawPeerWrites(root string, patterns ...string) ([]rawWriteViolation, error) {
	fset := token.NewFileSet()
	loaded, err := packages.Load(&packages.Config{
		Dir: root, Fset: fset, Tests: false,
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
			packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
	}, patterns...)
	if err != nil {
		return nil, err
	}
	var violations []rawWriteViolation
	for _, pkg := range loaded {
		if len(pkg.Errors) > 0 {
			return nil, fmt.Errorf("load %s: %s", pkg.PkgPath, pkg.Errors[0])
		}
		for fileIndex, file := range pkg.Syntax {
			filename := pkg.CompiledGoFiles[fileIndex]
			ast.Inspect(file, func(node ast.Node) bool {
				selector, ok := node.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				kind := rawPeerWriteKind(pkg, selector)
				function := enclosingFunction(file, selector.Pos())
				if kind != "" && !allowedRawPeerWrite(filename, function, kind) {
					violations = append(violations, rawWriteViolation{kind: kind, position: fset.Position(selector.Pos())})
				}
				return true
			})
		}
	}
	return violations, nil
}

func enclosingFunction(file *ast.File, pos token.Pos) string {
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if ok && function.Body != nil && function.Body.Pos() <= pos && pos <= function.Body.End() {
			return function.Name.Name
		}
	}
	return ""
}

func rawPeerWriteKind(pkg *packages.Package, selector *ast.SelectorExpr) string {
	switch selector.Sel.Name {
	case "ToPeer", "enqueueFrame":
		return selector.Sel.Name
	case "Send":
		selection := pkg.TypesInfo.Selections[selector]
		if selection == nil {
			return ""
		}
		method := selection.Obj()
		if method == nil || method.Pkg() == nil {
			return ""
		}
		signature, _ := method.Type().(*types.Signature)
		if isAuthMessageSend(signature) {
			return "transport.Send"
		}
		receiver := ""
		if signature != nil && signature.Recv() != nil {
			receiver = types.TypeString(signature.Recv().Type(), func(*types.Package) string { return "" })
		}
		if method.Pkg().Path() == "github.com/BSVanon/Anvil/internal/gossip" && strings.Contains(receiver, "ServerWSTransport") {
			return "transport.Send"
		}
		if method.Pkg().Path() == "github.com/bsv-blockchain/go-sdk/auth" && strings.Contains(receiver, "Transport") {
			return "transport.Send"
		}
		if method.Pkg().Path() == "golang.org/x/net/websocket" {
			return "writer.Send"
		}
	}
	return ""
}

func isAuthMessageSend(signature *types.Signature) bool {
	if signature == nil || signature.Params().Len() != 2 || signature.Results().Len() != 1 {
		return false
	}
	qualified := func(t types.Type) string {
		return types.TypeString(t, func(pkg *types.Package) string { return pkg.Path() })
	}
	return qualified(signature.Params().At(0).Type()) == "context.Context" &&
		qualified(signature.Params().At(1).Type()) == "*github.com/bsv-blockchain/go-sdk/auth.AuthMessage" &&
		qualified(signature.Results().At(0).Type()) == "error"
}

func allowedRawPeerWrite(filename, function, kind string) bool {
	base := filepath.Base(filename)
	switch kind {
	case "ToPeer":
		return base == "class_policy.go" && (function == "sendApplication" || function == "sendControl")
	case "enqueueFrame":
		return base == "transport.go" && function == "Send"
	case "writer.Send":
		return base == "transport_writer.go" && function == "writeLoop"
	case "transport.Send":
		return false
	default:
		return false
	}
}
