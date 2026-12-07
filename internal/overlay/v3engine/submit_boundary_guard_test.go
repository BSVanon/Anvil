package v3engine

import (
	"fmt"
	"go/ast"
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
	var enginePkg *types.Package
	seen := make(map[*types.Package]bool)
	for _, pkg := range loaded {
		if len(pkg.Errors) != 0 {
			return nil, fmt.Errorf("load %s: %s", pkg.PkgPath, pkg.Errors[0])
		}
		if enginePkg == nil {
			enginePkg = findPackage(pkg.Types, canonicalEnginePackage, seen)
		}
	}
	if enginePkg == nil {
		return nil, fmt.Errorf("the canonical engine package %s is not imported by any scanned package", canonicalEnginePackage)
	}
	for _, pkg := range loaded {
		for _, file := range pkg.Syntax {
			violations = append(violations, canonicalBoundaryViolationsInFile(fset, file, pkg.TypesInfo, enginePkg)...)
		}
	}
	sort.Strings(violations)
	return violations, nil
}

// findPackage returns the package at path among pkg and what it imports,
// transitively, or nil.
func findPackage(pkg *types.Package, path string, seen map[*types.Package]bool) *types.Package {
	if pkg == nil || seen[pkg] {
		return nil
	}
	seen[pkg] = true
	if pkg.Path() == path {
		return pkg
	}
	for _, imported := range pkg.Imports() {
		if found := findPackage(imported, path, seen); found != nil {
			return found
		}
	}
	return nil
}

// boundaryTarget is what a guarded use resolved to: the guarded name, and
// whether the call reaches it through an interface the engine satisfies
// rather than through the engine's own type.
type boundaryTarget struct {
	name         string
	viaInterface bool
}

func canonicalBoundaryViolationsInFile(fset *token.FileSet, file *ast.File, info *types.Info, enginePkg *types.Package) []string {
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
		var expr ast.Expr
		var target *boundaryTarget
		switch typed := node.(type) {
		case *ast.SelectorExpr:
			expr, target = typed, canonicalBoundaryTarget(info, typed, enginePkg)
		case *ast.Ident:
			// A bare identifier is a dot-imported constructor. The
			// identifier after a dot is checked through its selector.
			if selector, ok := parents[typed].(*ast.SelectorExpr); ok && selector.Sel == typed {
				return true
			}
			expr, target = typed, canonicalConstructor(info, typed, enginePkg)
		default:
			return true
		}
		if target == nil || allowedCanonicalBoundary(fset, expr, parents, target) {
			return true
		}
		violations = append(violations, fset.Position(expr.Pos()).String()+" uses "+target.name)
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

// canonicalConstructor resolves ident to the engine package's
// NewOverlayGASPStorage, however that package was imported.
func canonicalConstructor(info *types.Info, ident *ast.Ident, enginePkg *types.Package) *boundaryTarget {
	if ident.Name != "NewOverlayGASPStorage" {
		return nil
	}
	function, ok := info.Uses[ident].(*types.Func)
	if !ok || function.Pkg() == nil || function.Pkg().Path() != enginePkg.Path() {
		return nil
	}
	return &boundaryTarget{name: ident.Name}
}

func canonicalBoundaryTarget(info *types.Info, selector *ast.SelectorExpr, enginePkg *types.Package) *boundaryTarget {
	if selector.Sel.Name == "NewOverlayGASPStorage" {
		return canonicalConstructor(info, selector.Sel, enginePkg)
	}
	if _, ok := canonicalSubmitWrappers[selector.Sel.Name]; !ok {
		return nil
	}
	selection := info.Selections[selector]
	if selection == nil {
		return nil
	}
	method, ok := selection.Obj().(*types.Func)
	if !ok {
		return nil
	}
	signature, ok := method.Type().(*types.Signature)
	if !ok || signature.Recv() == nil {
		return nil
	}
	receiver := types.Unalias(signature.Recv().Type())
	if pointer, ok := receiver.(*types.Pointer); ok {
		receiver = types.Unalias(pointer.Elem())
	}
	if _, isInterface := receiver.Underlying().(*types.Interface); isInterface {
		if !interfaceMethodOfEngine(method.Name(), signature, enginePkg) {
			return nil
		}
		return &boundaryTarget{name: selector.Sel.Name, viaInterface: true}
	}
	named, ok := receiver.(*types.Named)
	if !ok || named.Obj().Name() != "Engine" || named.Obj().Pkg() == nil || named.Obj().Pkg().Path() != enginePkg.Path() {
		return nil
	}
	return &boundaryTarget{name: selector.Sel.Name}
}

// interfaceMethodOfEngine reports whether an interface's method of this name
// and signature is one the engine's own method of that name satisfies, so a
// call through it reaches the engine's unwrapped entry whenever the value
// behind the interface is the engine.
func interfaceMethodOfEngine(name string, signature *types.Signature, enginePkg *types.Package) bool {
	object := enginePkg.Scope().Lookup("Engine")
	if object == nil {
		return false
	}
	own, _, _ := types.LookupFieldOrMethod(types.NewPointer(object.Type()), true, enginePkg, name)
	ownMethod, ok := own.(*types.Func)
	if !ok {
		return false
	}
	return types.Identical(ownMethod.Type().(*types.Signature), signature)
}

// interfaceDispatchAllowlist names, by file and enclosing function, the only
// places that may call a guarded entry through an interface the engine
// satisfies: the legacy shim's fallback when its engine is not the canonical
// type (a test double); its guarded branch precedes it in the same function.
var interfaceDispatchAllowlist = map[string]string{
	"internal/overlay/legacyshim/guarded.go": "runSubmit",
}

func allowedCanonicalBoundary(fset *token.FileSet, selector ast.Expr, parents map[ast.Node]ast.Node, target *boundaryTarget) bool {
	call, ok := parents[selector].(*ast.CallExpr)
	if !ok || call.Fun != selector {
		return false
	}
	filename := filepath.ToSlash(fset.Position(selector.Pos()).Filename)
	wrapperFile, wrapperFunction := "internal/overlay/v3engine/submit_boundary.go", canonicalSubmitWrappers[target.name]
	switch {
	case target.viaInterface:
		allowedFunction := ""
		for file, function := range interfaceDispatchAllowlist {
			if strings.HasSuffix(filename, "/"+file) || filename == file {
				allowedFunction = function
			}
		}
		if allowedFunction == "" {
			return false
		}
		wrapperFunction = allowedFunction
	case target.name == "NewOverlayGASPStorage":
		wrapperFile, wrapperFunction = "internal/overlay/v3engine/gasp_storage.go", "NewGASPStorage"
		fallthrough
	default:
		if !strings.HasSuffix(filename, "/"+wrapperFile) && filename != wrapperFile {
			return false
		}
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
