package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"

	"github.com/stretchr/testify/require"
)

// The daemon wires listeners in separate goroutines. Assert the order at the
// call site so the test catches a startup race without scheduling a request
// into a tiny window between the two initializations.
func TestSidecarPublicationPrecedesDaemonListeners(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "api_wire.go", nil, 0)
	require.NoError(t, err)
	var events []string
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			switch fn := n.Fun.(type) {
			case *ast.SelectorExpr:
				switch fn.Sel.Name {
				case "prepareSidecars", "startMesh", "startGASP", "ListenAndServe", "ListenAndServeTLS":
					events = append(events, fn.Sel.Name)
				}
			case *ast.Ident:
				switch fn.Name {
				case "prepareGateway", "startSidecars", "startGateway":
					events = append(events, fn.Name)
				}
			}
		}
		return true
	})
	require.Equal(t, []string{"prepareSidecars", "prepareGateway", "startSidecars", "startMesh", "startGASP", "startGateway",
		"ListenAndServeTLS", "ListenAndServe"}, events)
}
