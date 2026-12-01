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

func TestDeclarationValidationMessagesDoNotEchoValues(t *testing.T) {
	const hostile = "secret=abc"
	tests := []struct {
		name string
		edit func(*Declaration)
	}{
		{"manager", func(declaration *Declaration) { declaration.Manager = hostile }},
		{"service", func(declaration *Declaration) { declaration.Service = hostile }},
		{"rule name", func(declaration *Declaration) { declaration.Admission.Rules[0].Name = hostile }},
		{"capture name", func(declaration *Declaration) { declaration.Admission.Rules[0].Captures[0].Name = hostile }},
		{"lookup combine", func(declaration *Declaration) { declaration.Lookup.Combine = hostile }},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := Parse(encodedDeclaration(t, test.edit))
			typed, ok := err.(*Error)
			if !ok {
				t.Fatalf("error=%#v, want fixed-code validation error", err)
			}
			if strings.Contains(typed.Message, hostile) {
				t.Fatalf("message %q contains submitted value", typed.Message)
			}
		})
	}
}

func TestErrorMessagesAreFixedLiterals(t *testing.T) {
	set := token.NewFileSet()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		if name == "errors.go" || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(set, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok || !callsFail(call.Fun) {
				return true
			}
			messageIsLiteral := len(call.Args) == 2
			if messageIsLiteral {
				literal, ok := call.Args[1].(*ast.BasicLit)
				messageIsLiteral = ok && literal.Kind == token.STRING
			}
			if !messageIsLiteral {
				t.Errorf("%s:%d fail message must be one fixed literal", name, set.Position(call.Pos()).Line)
			}
			return true
		})
	}
}

func callsFail(expression ast.Expr) bool {
	switch value := expression.(type) {
	case *ast.Ident:
		return value.Name == "fail"
	case *ast.SelectorExpr:
		return value.Sel.Name == "fail"
	default:
		return false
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
