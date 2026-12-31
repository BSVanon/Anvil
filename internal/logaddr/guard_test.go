package logaddr

import (
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

const loadMode = packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
	packages.NeedImports | packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo

func load(t *testing.T, dir string, patterns ...string) []*packages.Package {
	t.Helper()
	return loadWithTags(t, dir, []string{"-tags=nobdk"}, patterns...)
}

func loadWithTags(t *testing.T, dir string, tags []string, patterns ...string) []*packages.Package {
	t.Helper()
	pkgs, err := packages.Load(&packages.Config{
		Mode: loadMode, Dir: dir, Tests: false,
		BuildFlags: tags,
		Env:        append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod"),
	}, patterns...)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if n := packages.PrintErrors(pkgs); n != 0 {
		t.Fatalf("load: %d package errors", n)
	}
	return pkgs
}

// TestNoClientAddressReachesALogOutsideLogaddr is the guard: across the
// whole module, no RemoteAddr, X-Forwarded-For, X-Real-IP or Forwarded value
// (nor the clientkey results derived from them) reaches a log call except
// through this package, and messaging-family code does not use this package.
func TestNoClientAddressReachesALogOutsideLogaddr(t *testing.T) {
	_, current, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(current), "..", ".."))
	pkgs := load(t, root, "./...")
	if len(pkgs) < 20 {
		t.Fatalf("guard loaded only %d packages; it is not scanning the module", len(pkgs))
	}
	for _, f := range scanModule(pkgs, true).findings {
		t.Errorf("%s", f)
	}
}

const fixtureGoMod = "module fixture\n\ngo 1.21\n"

const fixtureLogaddr = `package logaddr

import "log"

func Args(key, addr string) []any { return nil }
func Value(addr string) string    { return "" }
func ErrorLog() *log.Logger       { return nil }
`

// writeFixture builds a throwaway module with a logaddr package of the same
// import-path suffix and the given extra files, and scans it.
func scanFixture(t *testing.T, files map[string]string) []finding {
	t.Helper()
	return scanFixtureReport(t, files).findings
}

func scanFixtureReport(t *testing.T, files map[string]string) scanReport {
	t.Helper()
	dir := t.TempDir()
	if _, ok := files["go.mod"]; !ok {
		files["go.mod"] = fixtureGoMod
	}
	files["internal/logaddr/logaddr.go"] = fixtureLogaddr
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return scanModule(load(t, dir, "./..."), false)
}

func TestGuardFailsOnPlantedLines(t *testing.T) {
	cases := map[string]string{
		"direct RemoteAddr": `package p
import ("log/slog"; "net/http")
func h(r *http.Request) { slog.Warn("x", "addr", r.RemoteAddr) }`,
		"forwarded header": `package p
import ("log"; "net/http")
func h(r *http.Request) { log.Printf("from %s", r.Header.Get("X-Forwarded-For")) }`,
		"real ip via variable": `package p
import ("log/slog"; "net/http"; "strings")
func h(r *http.Request) {
	v := strings.TrimSpace(r.Header.Get("x-real-ip"))
	args := []any{"a", 1}
	args = append(args, "ip", v)
	slog.Default().Warn("x", args...)
}`,
		"Forwarded header, lower case": `package p
import ("log/slog"; "net/http")
func h(r *http.Request) { host := r.Header.Values("forwarded"); slog.Info("x", "f", host) }`,
		"conn RemoteAddr method": `package p
import ("log"; "net")
func h(c net.Conn) { log.Println(c.RemoteAddr()) }`,
		"wrapper named warn": `package p
import "net/http"
type s struct{ warn func(string, ...any) }
func (x *s) h(r *http.Request) { x.warn("x", "addr", r.RemoteAddr) }`,
		"messaging family may not import logaddr": `package queue
import "fixture/internal/logaddr"
var _ = logaddr.Value`,
	}
	for name, src := range cases {
		dir := "p"
		if strings.HasPrefix(name, "messaging") {
			dir = "queue"
		}
		got := scanFixture(t, map[string]string{dir + "/f.go": src})
		if len(got) == 0 {
			t.Errorf("%s: guard did not fail on the planted line", name)
		}
	}
}

func TestGuardAllowsSanctionedAndHarmlessLines(t *testing.T) {
	src := `package p
import ("log/slog"; "net/http"; "fixture/internal/logaddr")
func h(r *http.Request) {
	args := []any{"route", r.Pattern}
	args = append(args, logaddr.Args("remote_addr", r.RemoteAddr)...)
	slog.Warn("ok", args...)
	slog.Warn("ok", "addr", logaddr.Value(r.Header.Get("X-Forwarded-For")))
	slog.Warn("ok", "has", r.Header.Get("Authorization") != "", "n", len(r.RemoteAddr))
}`
	if got := scanFixture(t, map[string]string{"p/f.go": src}); len(got) != 0 {
		t.Fatalf("guard flagged sanctioned lines: %v", got)
	}
}

// TestLogPrivacyReport enforces the logging rule in the repaired packages.
// Findings follow the package containing the log sink. Other packages still
// report findings while their sites are repaired.
func TestLogPrivacyReport(t *testing.T) {
	_, current, _, _ := runtime.Caller(0)
	root := filepath.Clean(filepath.Join(filepath.Dir(current), "..", ".."))
	for _, tags := range [][]string{nil, {"-tags=nobdk"}} {
		pkgs := loadWithTags(t, root, tags, "./...")
		if len(pkgs) < 20 {
			t.Fatalf("guard loaded only %d packages; it is not scanning the module", len(pkgs))
		}
		report := scanModule(pkgs, false)
		t.Logf("build flags %v", tags)
		linked := daemonLinkedDirs(t, pkgs)
		for _, f := range report.unresolved {
			t.Logf("%s", f)
		}
		for _, f := range report.findings {
			if enforcedLogFinding(root, f) && sourceLinked(root, f, linked) {
				t.Errorf("%s", f)
			} else {
				t.Logf("%s", f)
			}
		}
	}
}

func logFindingPackage(root string, f finding) string {
	pos := f.sink
	if !pos.IsValid() {
		pos = f.pos
	}
	file, err := filepath.Rel(root, pos.Filename)
	if err != nil {
		return ""
	}
	return filepath.ToSlash(filepath.Dir(file))
}

func logPackageInTrees(pkg string, trees []string) bool {
	return slices.ContainsFunc(trees, func(tree string) bool {
		return pkg == tree || strings.HasPrefix(pkg, tree+"/")
	})
}

func inEnforcedLogPackage(root string, f finding) bool {
	pkg := logFindingPackage(root, f)
	return logPackageInTrees(pkg, enforcedLogTrees) || logPackageInTrees(pkg, typedLogTrees)
}

func enforcedLogFinding(root string, f finding) bool {
	// Keep request and address enforcement in the earlier trees while the
	// remaining packages clear their private diagnostics.
	if f.bits == privateDiagnostic {
		return logPackageInTrees(logFindingPackage(root, f), typedLogTrees)
	}
	return inEnforcedLogPackage(root, f)
}

var enforcedLogTrees = []string{
	"internal/overlay",
	"internal/gossip",
	"internal/p2p",
	"internal/refusallog",
	"internal/goodneighbour",
	"internal/headers",
	"internal/logaddr",
	"internal/netguard",
	"internal/sitewatch",
}

var typedLogTrees = []string{
	"internal/api",
	"internal/overlay",
	"internal/wallet",
	"internal/ordtrack",
	"internal/content",
	"internal/spv",
	"internal/channels",
	"internal/capbox",
	"internal/txrelay",
	"internal/sidecar",
}

func TestLogPrivacyPackageScope(t *testing.T) {
	for _, pkg := range []string{
		"gossip", "p2p", "refusallog", "goodneighbour", "headers", "logaddr", "netguard", "sitewatch",
		"wallet", "ordtrack", "content", "spv", "channels", "capbox",
		"txrelay", "sidecar",
	} {
		t.Run(pkg, func(t *testing.T) {
			root := t.TempDir()
			for path, want := range map[string]bool{
				pkg: true, pkg + "/nested": true, pkg + "extra": false,
			} {
				pos := token.Position{Filename: filepath.Join(root, "internal", path, "log.go"), Line: 1}
				if got := inEnforcedLogPackage(root, finding{sink: pos}); got != want {
					t.Errorf("enforcement for %s = %t, want %t", path, got, want)
				}
			}
		})
	}
}

func TestLogPrivacyTypedPackageScope(t *testing.T) {
	root := t.TempDir()
	for pkg, want := range map[string]bool{
		"wallet": true, "ordtrack": true, "content": true, "spv": true, "channels": true, "capbox": true,
		"wallet/nested": true, "walletextra": false, "gateway": false, "headers": false,
		"api": true, "overlay": true, "overlay/v3engine": true, "overlayextra": false,
		"txrelay": true, "sidecar": true,
	} {
		sink := token.Position{Filename: filepath.Join(root, "internal", pkg, "log.go"), Line: 1}
		f := finding{sink: sink, bits: privateDiagnostic}
		if got := enforcedLogFinding(root, f); got != want {
			t.Errorf("diagnostic enforcement for %s = %t, want %t", pkg, got, want)
		}
	}
	sink := token.Position{Filename: filepath.Join(root, "internal", "headers", "log.go"), Line: 1}
	if !enforcedLogFinding(root, finding{sink: sink, bits: upstream | privateDiagnostic}) {
		t.Error("request and upstream values still require enforcement in earlier packages")
	}
}

func TestLogPrivacyScopeFollowsSink(t *testing.T) {
	files := map[string]string{
		"internal/api/api.go": `package api
import (
	"net/http"
	"log/slog"
	"fixture/internal/overlay/storage"
	"fixture/internal/overlayextra"
)
func Handle(r *http.Request) {
	value := r.PathValue("item")
	slog.Warn("direct", "value", value)
	storage.Log(value)
	overlayextra.Log(value)
}`,
		"internal/overlay/storage/storage.go": `package storage
import "log/slog"
func Log(value string) { slog.Warn("nested", "value", value) }`,
		"internal/overlayextra/outside.go": `package overlayextra
import (
	"net/http"
	"log/slog"
	"fixture/internal/overlay/storage"
)
func Log(value string) { slog.Warn("outside", "value", value) }
func Handle(r *http.Request) { storage.Log(r.PathValue("item")) }`,
	}
	findings := scanFixture(t, files)
	if len(findings) != 4 {
		t.Fatalf("want four findings, got %v", findings)
	}
	enforced := 0
	for _, f := range findings {
		dir := filepath.Dir(f.pos.Filename)
		root := filepath.Clean(filepath.Join(dir, "..", ".."))
		if inEnforcedLogPackage(root, f) {
			enforced++
			if strings.HasSuffix(f.sink.Filename, "outside.go") {
				t.Errorf("outside sink was enforced: %s", f)
			}
		} else if !strings.HasSuffix(f.sink.Filename, "outside.go") {
			t.Errorf("in-scope sink was report-only: %s", f)
		}
	}
	if enforced != 3 {
		t.Errorf("enforced %d findings, want 3", enforced)
	}
}

// daemonLinkedDirs returns the module directories the daemon binary links. A
// finding whose source lives only in test-support code the daemon never links
// (for example internal/overlay/hostiletest) is reported, not enforced: it
// cannot reach a production log. The set fails closed: a load without the
// import graph, or a daemon that seems to link almost nothing, stops the test.
func daemonLinkedDirs(t *testing.T, pkgs []*packages.Package) map[string]bool {
	t.Helper()
	const module = "github.com/BSVanon/Anvil/"
	byPath := map[string]*packages.Package{}
	for _, p := range pkgs {
		if p.ID == p.PkgPath {
			byPath[p.PkgPath] = p
		}
	}
	daemon := byPath[module+"cmd/anvil"]
	if daemon == nil {
		t.Fatal("guard: the daemon package is not loaded, so the linked set is unknown")
	}
	dirs := map[string]bool{}
	var walk func(*packages.Package)
	walk = func(p *packages.Package) {
		dir := strings.TrimPrefix(p.PkgPath, module)
		if dirs[dir] {
			return
		}
		dirs[dir] = true
		for path := range p.Imports {
			if dep := byPath[path]; dep != nil && strings.HasPrefix(path, module) {
				walk(dep)
			}
		}
	}
	walk(daemon)
	if len(dirs) < 40 || !dirs["internal/wallet"] || !dirs["internal/api"] || dirs["internal/overlay/hostiletest"] {
		t.Fatalf("guard: implausible daemon link set (%d directories)", len(dirs))
	}
	return dirs
}

func sourceLinked(root string, f finding, linked map[string]bool) bool {
	file, err := filepath.Rel(root, f.pos.Filename)
	if err != nil {
		return true
	}
	return linked[filepath.ToSlash(filepath.Dir(file))]
}
