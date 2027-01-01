package lookupguard

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// Also inventory unrelated .Lookup methods so a new direct caller cannot
// hide behind an unrecognized receiver, local name, or type alias.
var allowedLookupCalls = map[string]string{
	"cmd/anvil/deploy.go:user.Lookup":                                      "operating system",
	"cmd/anvil/deploy_chown_linux.go:user.Lookup":                          "operating system",
	"cmd/anvil/doctor_gateway.go:user.Lookup":                              "operating system",
	"cmd/anvil/doctor_report.go:txtResolver.Lookup":                        "DNS",
	"cmd/anvil/gateway_cli_sites.go:resolver.Lookup":                       "DNS",
	"cmd/anvil/gateway_wire.go:resolver.Lookup":                            "DNS",
	"cmd/anvil/upgrade_auto_units.go:user.Lookup":                          "operating system",
	"internal/gateway/policy.go:p.txt.Lookup":                              "DNS",
	"internal/gateway/tracked.go:p.txt.Lookup":                             "DNS",
	"internal/overlay/interop/runner.go:reg.Lookup":                        "vector registry",
	"cmd/anvil/federation_advert_admission.go:facilitator.Lookup":          "remote facilitator",
	"internal/overlay/peerhygiene/peerhygiene.go:f.inner.Lookup":           "remote facilitator",
	"internal/overlay/federation/formula_lookup.go:f.LookupService.Lookup": "discovery service only",
	"internal/overlay/legacyshim/query.go:s.Engine.Lookup":                 "legacy alternate engine refuses identity",
	"internal/overlay/legacyshim/query.go:lookupguard.Lookup":              "guarded selection",
	"internal/overlay/lookupguard/lookup.go:service.Lookup":                "guarded selection",
	"internal/overlay/v3engine/detached.go:l.inner.Lookup":                 "forwards to guarded service entry",
	"internal/overlay/v3engine/engine.go:c.inner.Lookup":                   "forwards to guarded service entry",
}

func TestLookupDirectCallerSourceScan(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(file), "../../..")
	seen := map[string]int{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && path != root {
			name := d.Name()
			if strings.HasPrefix(name, ".") || name == "third_party" || name == "vendor" || name == "testdata" {
				return fs.SkipDir
			}
		}
		if d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		fset := token.NewFileSet()
		source, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		ast.Inspect(source, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Lookup" {
				return true
			}
			var name bytes.Buffer
			if err := format.Node(&name, fset, sel); err != nil {
				t.Error(err)
				return true
			}
			key := filepath.ToSlash(rel) + ":" + name.String()
			seen[key]++
			if allowedLookupCalls[key] == "" || seen[key] > 1 {
				t.Errorf("%s: unexpected direct call to %s", fset.Position(sel.Pos()), name.String())
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for site := range allowedLookupCalls {
		if seen[site] == 0 {
			t.Errorf("remove former lookup call from the inventory: %s", site)
		}
	}
}
