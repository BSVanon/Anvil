package lookups

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestIdentityWriterOwnsNamespace(t *testing.T) {
	const root = "../../.."
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if path != root && (strings.HasPrefix(entry.Name(), ".") || entry.Name() == "testdata" || entry.Name() == "third_party") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		switch rel {
		case "internal/overlay/lookups/identity_writer.go",
			"internal/overlay/lookups/identity_writer_visibility.go",
			"internal/overlay/lookups/identity_evidence.go":
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(body, []byte("identity")) {
			return err
		}
		file, err := parser.ParseFile(fset, path, body, 0)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			var namespace, mutation bool
			ast.Inspect(decl, func(n ast.Node) bool {
				switch n := n.(type) {
				case *ast.BasicLit:
					namespace = namespace || strings.Contains(n.Value, "lk_identity:")
				case *ast.Ident:
					namespace = namespace || strings.HasPrefix(n.Name, "identity") &&
						(strings.HasSuffix(n.Name, "Prefix") || n.Name == "identityHashKey" ||
							n.Name == "identitySideKey" || n.Name == "identityClockKey")
				case *ast.CallExpr:
					if selector, ok := n.Fun.(*ast.SelectorExpr); ok {
						switch selector.Sel.Name {
						case "Put", "Delete", "Write":
							mutation = true
						}
					}
				}
				return true
			})
			if namespace && mutation {
				t.Errorf("%s writes identity keys outside the writer", fset.Position(decl.Pos()))
			}
		}
		return nil
	})
	require.NoError(t, err)
}
