package logaddr

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"
)

const loadMode = packages.NeedName | packages.NeedFiles | packages.NeedCompiledGoFiles |
	packages.NeedImports | packages.NeedTypes | packages.NeedSyntax | packages.NeedTypesInfo

func load(t *testing.T, dir string, patterns ...string) []*packages.Package {
	t.Helper()
	pkgs, err := packages.Load(&packages.Config{
		Mode: loadMode, Dir: dir, Tests: false,
		BuildFlags: []string{"-tags=nobdk"},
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
	for _, f := range scanPackages(pkgs) {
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
	dir := t.TempDir()
	files["go.mod"] = fixtureGoMod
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
	return scanPackages(load(t, dir, "./..."))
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
	args := []any{"route", r.URL.Path}
	args = append(args, logaddr.Args("remote_addr", r.RemoteAddr)...)
	slog.Warn("ok", args...)
	slog.Warn("ok", "addr", logaddr.Value(r.Header.Get("X-Forwarded-For")))
	slog.Warn("ok", "has", r.Header.Get("Authorization") != "", "n", len(r.RemoteAddr))
}`
	if got := scanFixture(t, map[string]string{"p/f.go": src}); len(got) != 0 {
		t.Fatalf("guard flagged sanctioned lines: %v", got)
	}
}
