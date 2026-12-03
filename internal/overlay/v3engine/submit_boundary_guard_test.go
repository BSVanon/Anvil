package v3engine

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

const canonicalEnginePackage = "github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"

var canonicalSubmitWrappers = map[string]string{
	"Submit":             "Submit",
	"SubmitParsedBeef":   "SubmitParsedBeef",
	"StartGASPSync":      "StartGASPSync",
	"SyncAdvertisements": "SyncAdvertisements",
}

func TestCanonicalEngineSubmitBoundaryGuard(t *testing.T) {
	_, current, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(current), "..", "..", ".."))
	violations, err := scanCanonicalEngineBoundaries(root, "./...")
	if err != nil {
		t.Fatal(err)
	}
	if len(violations) != 0 {
		t.Fatalf("canonical engine call bypassed its attempt wrapper:\n%s", strings.Join(violations, "\n"))
	}
}

func TestCanonicalEngineSubmitBoundaryGuardFixtures(t *testing.T) {
	const header = `package fixture
type Engine struct{}
func (*Engine) Submit() {}
`
	tests := []struct {
		name, filename, body string
		want                 int
	}{
		{
			name: "direct_call_in_another_file", filename: "internal/overlay/v3engine/bypass.go",
			body: `func bypass(engine *Engine) { engine.Submit() }`, want: 1,
		},
		{
			name: "method_value", filename: "internal/overlay/v3engine/bypass.go",
			body: `func bypass(engine *Engine) { _ = engine.Submit }`, want: 1,
		},
		{
			name: "closure", filename: "internal/overlay/v3engine/bypass.go",
			body: `func bypass(engine *Engine) { _ = func() { engine.Submit() } }`, want: 1,
		},
		{
			name: "wrapper_itself", filename: "internal/overlay/v3engine/submit_boundary.go",
			body: `func Submit(engine *Engine) { engine.Submit() }`, want: 0,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			violations := fixtureCanonicalBoundaryViolations(t, test.filename, header+test.body+"\n")
			if len(violations) != test.want {
				t.Fatalf("guard violations = %v, want %d", violations, test.want)
			}
		})
	}
}

func fixtureCanonicalBoundaryViolations(t *testing.T, filename, source string) []string {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Uses:       make(map[*ast.Ident]types.Object),
	}
	if _, err := new(types.Config).Check("fixture", fset, []*ast.File{file}, info); err != nil {
		t.Fatal(err)
	}
	return canonicalBoundaryViolationsInFile(fset, file, info, "fixture")
}

func scanCanonicalEngineBoundaries(root string, patterns ...string) ([]string, error) {
	fset := token.NewFileSet()
	loaded, err := packages.Load(&packages.Config{
		Dir: root, Fset: fset, Tests: false, Env: append(os.Environ(), "GOWORK=off"),
		BuildFlags: []string{"-tags=nobdk"},
		Mode: packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
			packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
	}, patterns...)
	if err != nil {
		return nil, err
	}
	var violations []string
	for _, pkg := range loaded {
		if len(pkg.Errors) != 0 {
			return nil, fmt.Errorf("load %s: %s", pkg.PkgPath, pkg.Errors[0])
		}
		for _, file := range pkg.Syntax {
			violations = append(violations, canonicalBoundaryViolationsInFile(
				fset, file, pkg.TypesInfo, canonicalEnginePackage,
			)...)
		}
	}
	sort.Strings(violations)
	return violations, nil
}

func canonicalBoundaryViolationsInFile(fset *token.FileSet, file *ast.File, info *types.Info, enginePackage string) []string {
	parents := make(map[ast.Node]ast.Node)
	ast.Inspect(file, func(node ast.Node) bool {
		if node == nil {
			return true
		}
		for _, child := range boundaryNodeChildren(node) {
			parents[child] = node
		}
		return true
	})
	var violations []string
	ast.Inspect(file, func(node ast.Node) bool {
		selector, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		name, target := canonicalBoundaryTarget(info, selector, enginePackage)
		if !target || allowedCanonicalBoundary(fset, selector, parents, name) {
			return true
		}
		violations = append(violations, fset.Position(selector.Pos()).String()+" uses "+name)
		return true
	})
	return violations
}

func boundaryNodeChildren(node ast.Node) []ast.Node {
	var children []ast.Node
	ast.Inspect(node, func(child ast.Node) bool {
		if child == nil || child == node {
			return true
		}
		children = append(children, child)
		return false
	})
	return children
}

func canonicalBoundaryTarget(info *types.Info, selector *ast.SelectorExpr, enginePackage string) (string, bool) {
	if selector.Sel.Name == "NewOverlayGASPStorage" {
		function, ok := info.Uses[selector.Sel].(*types.Func)
		return selector.Sel.Name, ok && function.Pkg() != nil && function.Pkg().Path() == enginePackage
	}
	if _, ok := canonicalSubmitWrappers[selector.Sel.Name]; !ok {
		return "", false
	}
	selection := info.Selections[selector]
	if selection == nil {
		return "", false
	}
	method, ok := selection.Obj().(*types.Func)
	if !ok {
		return "", false
	}
	signature, ok := method.Type().(*types.Signature)
	if !ok || signature.Recv() == nil {
		return "", false
	}
	receiver := types.Unalias(signature.Recv().Type())
	if pointer, ok := receiver.(*types.Pointer); ok {
		receiver = types.Unalias(pointer.Elem())
	}
	named, ok := receiver.(*types.Named)
	return selector.Sel.Name, ok && named.Obj().Name() == "Engine" && named.Obj().Pkg() != nil &&
		named.Obj().Pkg().Path() == enginePackage
}

func allowedCanonicalBoundary(fset *token.FileSet, selector *ast.SelectorExpr, parents map[ast.Node]ast.Node, name string) bool {
	call, ok := parents[selector].(*ast.CallExpr)
	if !ok || call.Fun != selector {
		return false
	}
	filename := filepath.ToSlash(fset.Position(selector.Pos()).Filename)
	wrapperFile, wrapperFunction := "internal/overlay/v3engine/submit_boundary.go", canonicalSubmitWrappers[name]
	if name == "NewOverlayGASPStorage" {
		wrapperFile, wrapperFunction = "internal/overlay/v3engine/gasp_storage.go", "NewGASPStorage"
	}
	if !strings.HasSuffix(filename, "/"+wrapperFile) && filename != wrapperFile {
		return false
	}
	for node := parents[selector]; node != nil; node = parents[node] {
		switch typed := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.FuncDecl:
			return typed.Name.Name == wrapperFunction
		}
	}
	return false
}
