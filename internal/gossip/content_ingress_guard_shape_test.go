package gossip

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

func TestIngressGuardUsesWholeModuleVTA(t *testing.T) {
	_, current, _, _ := runtime.Caller(0)
	source := any(nil)
	if override := os.Getenv("ANVIL_TEST_INGRESS_GUARD_SOURCE"); override != "" {
		source = override
	}
	parsed, err := parser.ParseFile(token.NewFileSet(), filepath.Join(filepath.Dir(current), "content_ingress_guard_test.go"), source, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"golang.org/x/tools/go/packages":      false,
		"golang.org/x/tools/go/ssa":           false,
		"golang.org/x/tools/go/callgraph/vta": false,
		"golang.org/x/tools/go/callgraph/cha": false,
		"golang.org/x/tools/go/ssa/ssautil":   false,
	}
	for _, imported := range parsed.Imports {
		path, err := strconv.Unquote(imported.Path.Value)
		if err == nil {
			if _, required := want[path]; required {
				want[path] = true
			}
		}
	}
	for path, present := range want {
		if !present {
			t.Errorf("ingress guard does not import %s", path)
		}
	}
}
