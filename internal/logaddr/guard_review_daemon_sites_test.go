package logaddr

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLogPrivacyReviewDaemonSites(t *testing.T) {
	checkExactLogSites(t, []exactLogSite{
		{logSite{"../cmd/anvil/mesh_wire.go", "mesh: receiving live data from peers"}, "", 1},
		{logSite{"../cmd/anvil/mesh_wire.go", "mesh envelope received"}, "", 1},
		{logSite{"../cmd/anvil/overlay_wire.go", "overlay directory inspection failed. Check node.data_dir/overlay"}, "overlayStatErr", 1},
		{logSite{"../cmd/anvil/overlay_wire.go", "overlay directory open failed. Check node.data_dir/overlay"}, "err", 1},
		{logSite{"../cmd/anvil/prune.go", "prune-ads SHIP cleanup failed. Check node.data_dir/overlay"}, "err, slog.Int(\"deleted\", shipPlan.Deleted)", 1},
		{logSite{"../cmd/anvil/prune.go", "prune-ads SLAP cleanup failed. Check node.data_dir/overlay"}, "err, slog.Int(\"deleted\", slapPlan.Deleted)", 1},
		{logSite{"../cmd/anvil/header_wire.go", "  mesh listener configured: %t"}, "cfg.Node.Listen != \"\"", 1},
		{logSite{"../cmd/anvil/header_wire.go", "  REST listener configured: %t"}, "cfg.Node.APIListen != \"\"", 1},
		{logSite{"../cmd/anvil/migrate.go", "overlay-migrate: %s"}, "mode", 1},
		{logSite{"../cmd/anvil/outbound.go", "network setup failed. Check net.proxy and net.proxy_mode (%s)\n"}, "netguard.ErrorClass(err)", 1},
		{logSite{"../cmd/anvil/doctor_root_writer.go", "root observation write failed. Check the doctor observation service (%s)"}, "netguard.ErrorClass(err)", 1},
	})
}

func TestLogPrivacyFatalCallArguments(t *testing.T) {
	_, source, _, _ := runtime.Caller(0)
	files, err := filepath.Glob(filepath.Join(filepath.Dir(source), "../../cmd/anvil/*.go"))
	if err != nil {
		t.Fatal(err)
	}
	positions := token.NewFileSet()
	found := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") || filepath.Base(path) == "logging_fatal.go" {
			continue
		}
		file, err := parser.ParseFile(positions, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			callee, ok := call.Fun.(*ast.Ident)
			if !ok || (callee.Name != "fatalf" && callee.Name != "fatalError" && callee.Name != "fatalConfigError") {
				return true
			}
			found++
			if !hasFixedFatalArguments(call, callee.Name) {
				t.Errorf("%s: fatal call must have a fixed message and error class", positions.Position(call.Pos()))
			}
			return true
		})
	}
	if found == 0 {
		t.Fatal("no production fatal calls checked")
	}
}

func hasFixedFatalArguments(call *ast.CallExpr, callee string) bool {
	if len(call.Args) < 2 {
		return false
	}
	message, ok := call.Args[0].(*ast.BasicLit)
	if !ok || message.Kind != token.STRING || strings.Contains(message.Value, "%") {
		return false
	}
	if callee != "fatalf" {
		// The error-aware helpers classify the error and read its fixed reason.
		return true
	}
	switch class := call.Args[1].(type) {
	case *ast.BasicLit:
		return class.Kind == token.STRING
	case *ast.CallExpr:
		sel, _ := class.Fun.(*ast.SelectorExpr)
		return sel != nil && fixtureLogLabel(sel.X) == "netguard" && sel.Sel.Name == "ErrorClass" && len(class.Args) == 1
	}
	return false
}
