package declared

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

func TestSubobjectValidatorsCarryLocationContext(t *testing.T) {
	set := token.NewFileSet()
	grammarTypes := make(map[string]bool)
	typeFiles, err := filepath.Glob("types*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range typeFiles {
		file, err := parser.ParseFile(set, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range file.Decls {
			general, ok := declaration.(*ast.GenDecl)
			if !ok {
				continue
			}
			for _, specification := range general.Specs {
				typeSpec, ok := specification.(*ast.TypeSpec)
				if !ok {
					continue
				}
				grammarTypes[typeSpec.Name.Name] = true
			}
		}
	}
	validatorFiles, err := filepath.Glob("validate_*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range validatorFiles {
		file, err := parser.ParseFile(set, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, declaration := range file.Decls {
			function, ok := declaration.(*ast.FuncDecl)
			if !ok || !strings.HasPrefix(function.Name.Name, "validate") || !takesGrammarType(function.Type.Params, grammarTypes) {
				continue
			}
			if len(function.Type.Params.List) == 0 || expressionName(function.Type.Params.List[0].Type) != "validationContext" {
				t.Errorf("%s must take validationContext first", function.Name.Name)
			}
		}
	}
}

func takesGrammarType(fields *ast.FieldList, grammarTypes map[string]bool) bool {
	for _, field := range fields.List {
		if grammarTypes[expressionName(field.Type)] {
			return true
		}
	}
	return false
}

func expressionName(expression ast.Expr) string {
	switch value := expression.(type) {
	case *ast.Ident:
		return value.Name
	case *ast.StarExpr:
		return expressionName(value.X)
	case *ast.ArrayType:
		return expressionName(value.Elt)
	default:
		return ""
	}
}
