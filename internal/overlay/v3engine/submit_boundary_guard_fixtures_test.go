package v3engine

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"testing"
)

const fixtureHeader = `package fixture
type Engine struct{}
func (*Engine) Submit() {}
type submitter interface{ Submit() }
type otherSubmitter interface{ Submit(int) }
`

func TestCanonicalEngineSubmitBoundaryGuardFixtures(t *testing.T) {
	const other = "internal/overlay/v3engine/bypass.go"
	const shim = "internal/overlay/legacyshim/guarded.go"
	tests := []struct {
		name, filename, body string
		want                 int
	}{
		{name: "direct_call_in_another_file", filename: other,
			body: `func bypass(engine *Engine) { engine.Submit() }`, want: 1},
		{name: "method_value", filename: other,
			body: `func bypass(engine *Engine) { _ = engine.Submit }`, want: 1},
		{name: "closure", filename: other,
			body: `func bypass(engine *Engine) { _ = func() { engine.Submit() } }`, want: 1},
		{name: "wrapper_itself", filename: "internal/overlay/v3engine/submit_boundary.go",
			body: `func Submit(engine *Engine) { engine.Submit() }`, want: 0},
		{name: "interface_dispatch", filename: other,
			body: `func bypass(s submitter) { s.Submit() }`, want: 1},
		{name: "interface_method_value", filename: other,
			body: `func bypass(s submitter) { _ = s.Submit }`, want: 1},
		{name: "interface_method_expression", filename: other,
			body: `func bypass(s submitter) { _ = submitter.Submit }`, want: 1},
		{name: "interface_in_a_closure", filename: other,
			body: `func bypass(s submitter) { _ = func() { s.Submit() } }`, want: 1},
		{name: "interface_with_another_signature", filename: other,
			body: `func fine(s otherSubmitter) { s.Submit(1) }`, want: 0},
		{name: "interface_in_the_adapter_allowlist", filename: shim,
			body: `func runSubmit(s submitter) { s.Submit() }`, want: 0},
		{name: "interface_in_the_adapter_file_but_another_function", filename: shim,
			body: `func other(s submitter) { s.Submit() }`, want: 1},
		{name: "interface_in_a_closure_in_the_adapter", filename: shim,
			body: `func runSubmit(s submitter) { _ = func() { s.Submit() } }`, want: 1},
		{name: "interface_in_the_adapter_name_in_another_file", filename: other,
			body: `func runSubmit(s submitter) { s.Submit() }`, want: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			violations := fixtureBoundaryViolations(t, nil, test.filename, fixtureHeader+test.body+"\n")
			if len(violations) != test.want {
				t.Fatalf("guard violations = %v, want %d", violations, test.want)
			}
		})
	}
}

// TestCanonicalEngineConstructorGuardFixtures covers the constructor in a
// package of its own: imported with a name, with a dot, and a same-named
// function that is not the engine's.
func TestCanonicalEngineConstructorGuardFixtures(t *testing.T) {
	const engineSource = `package engine
type Engine struct{}
func NewOverlayGASPStorage() {}
`
	const storage = "internal/overlay/v3engine/gasp_storage.go"
	const other = "internal/overlay/v3engine/bypass.go"
	tests := []struct {
		name, filename, source string
		want                   int
	}{
		{name: "qualified_call", filename: other, want: 1,
			source: `package fixture
import "example.test/engine"
func bypass() { engine.NewOverlayGASPStorage() }`},
		{name: "dot_imported_call", filename: other, want: 1,
			source: `package fixture
import . "example.test/engine"
func bypass() { NewOverlayGASPStorage() }`},
		{name: "dot_imported_value", filename: other, want: 1,
			source: `package fixture
import . "example.test/engine"
func bypass() { _ = NewOverlayGASPStorage }`},
		{name: "renamed_import_call", filename: other, want: 1,
			source: `package fixture
import eng "example.test/engine"
func bypass() { eng.NewOverlayGASPStorage() }`},
		{name: "dot_imported_in_the_wrapper", filename: storage, want: 0,
			source: `package fixture
import . "example.test/engine"
func NewGASPStorage() { NewOverlayGASPStorage() }`},
		{name: "dot_imported_in_the_wrapper_file_elsewhere", filename: storage, want: 1,
			source: `package fixture
import . "example.test/engine"
func notTheWrapper() { NewOverlayGASPStorage() }`},
		{name: "same_name_not_the_engines", filename: other, want: 0,
			source: `package fixture
func NewOverlayGASPStorage() {}
func fine() { NewOverlayGASPStorage() }`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			violations := fixtureBoundaryViolations(t, map[string]string{"example.test/engine": engineSource}, test.filename, test.source+"\n")
			if len(violations) != test.want {
				t.Fatalf("guard violations = %v, want %d", violations, test.want)
			}
		})
	}
}

// fixtureImporter serves packages the fixture type-checked itself.
type fixtureImporter map[string]*types.Package

func (i fixtureImporter) Import(path string) (*types.Package, error) {
	if pkg, ok := i[path]; ok {
		return pkg, nil
	}
	return nil, &types.Error{Msg: "fixture has no package " + path}
}

// fixtureBoundaryViolations type-checks the fixture file and runs the guard on
// it. With no imports the fixture package is its own engine package; with
// imports, the one named example.test/engine is.
func fixtureBoundaryViolations(t *testing.T, imports map[string]string, filename, source string) []string {
	t.Helper()
	fset := token.NewFileSet()
	importer := fixtureImporter{}
	for path, src := range imports {
		file, err := parser.ParseFile(fset, path+".go", src, 0)
		if err != nil {
			t.Fatal(err)
		}
		pkg, err := new(types.Config).Check(path, fset, []*ast.File{file}, nil)
		if err != nil {
			t.Fatal(err)
		}
		importer[path] = pkg
	}
	file, err := parser.ParseFile(fset, filename, source, 0)
	if err != nil {
		t.Fatal(err)
	}
	info := &types.Info{
		Selections: make(map[*ast.SelectorExpr]*types.Selection),
		Uses:       make(map[*ast.Ident]types.Object),
	}
	pkg, err := (&types.Config{Importer: importer}).Check("fixture", fset, []*ast.File{file}, info)
	if err != nil {
		t.Fatal(err)
	}
	enginePkg := pkg
	if engine, ok := importer["example.test/engine"]; ok {
		enginePkg = engine
	}
	return canonicalBoundaryViolationsInFile(fset, file, info, enginePkg)
}
