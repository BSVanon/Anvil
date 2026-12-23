package netguard

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The call-graph guard: every outbound network call in the node's own code
// goes through this package, so net.proxy_mode, the public address guard
// and class-only errors apply to it. The scan is syntactic and per file: it
// resolves each file's import names and flags a selector that opens a
// connection or a name lookup on its own. It cannot see a dial made
// through a value it was handed (a *websocket.Config's DialContext, an
// http.RoundTripper from elsewhere); those values are built by this
// package's constructors, which the scan does cover. Third-party code is
// out of its reach, which is why Install wraps http.DefaultClient.

// forbiddenSelectors maps an import path to the selectors a file may not
// use outside internal/netguard.
var forbiddenSelectors = map[string]map[string]bool{
	"net": setOf("Dial", "DialTimeout", "DialTCP", "DialUDP", "DialIP", "DialUnix", "Dialer",
		"LookupHost", "LookupIP", "LookupAddr", "LookupCNAME", "LookupMX", "LookupNS",
		"LookupPort", "LookupSRV", "LookupTXT", "ResolveTCPAddr", "Resolver", "DefaultResolver"),
	"crypto/tls": setOf("Dial", "DialWithDialer", "Dialer"),
	"net/http": setOf("Client", "Transport", "DefaultClient", "DefaultTransport",
		"Get", "Post", "PostForm", "Head", "ProxyFromEnvironment"),
	"net/http/httputil":            setOf("NewSingleHostReverseProxy", "ReverseProxy"),
	"golang.org/x/net/websocket":   setOf("Dial", "DialConfig"),
	"github.com/gorilla/websocket": setOf("DefaultDialer", "Dialer"),
	"golang.org/x/net/proxy":       setOf("Direct"),
}

// publicConstructors are this package's Public-kind constructors. A file
// outside the package that uses one must log failures by ErrorClass or make
// the call through PublicDo, so a *url.Error never reaches a log or a
// reply.
// testOnlyHooks are exported for other packages' tests; non-test code may
// not call them.
var testOnlyHooks = setOf("ResetForTest", "SetRoundTripperForTest", "ResetOperatorHostsForTest")

var publicConstructors = setOf("PublicClient", "PublicTransport", "PublicDialer", "ExchangeDialer")

// allowlist is the reviewed set of files that use a forbidden selector,
// with the reason. Keys are slash paths from the repo root. A new entry
// needs a reason a reviewer can check.
var allowlist = map[string]map[string]string{
	"cmd/anvil/federation_member_sync.go": {
		"net/http.DefaultClient": "the overlay library's GASP calls use http.DefaultClient; Install wraps it in the guard, which sends a host the operator did not name (SetOperatorHosts) on the Public transport and an operator-named host on a Trusted one, so this file only passes it through",
	},
	"cmd/anvil/federation_loops.go": {
		"net/http.DefaultClient": "the standard-path GASP sync hands its remote http.DefaultClient, the client the pinned engine's StartGASPSync used; Install wraps it in the guard, which sends a host the operator did not name (SetOperatorHosts) on the Public transport and an operator-named host on a Trusted one, so this file only passes it through",
	},
	"internal/overlay/peerhygiene/resolver.go": {
		"net/http.DefaultClient": "the lookup resolver hands the SDK http.DefaultClient, which Install wraps in the guard (an origin the operator did not name goes on the Public transport, an operator-named one on a Trusted one)",
	},
	"internal/overlay/peerhygiene/bounded_facilitator.go": {
		"net/http.DefaultClient": "the bounded facilitator hands the SDK http.DefaultClient, which Install wraps in the guard (an origin the operator did not name goes on the Public transport, an operator-named one on a Trusted one)",
	},
	"internal/netguard/nettest/nettest.go": {
		"net.DialTimeout": "the test-only fake SOCKS server connects its recorded target to an in-process backend",
		"netguard.ResetForTest:test-only hook in non-test code": "this package is the test-only helper that owns the reset-and-restore lifecycle",
	},
}

// typeSelectors are the forbidden selectors that name a type. Naming one
// (a *http.Client field or parameter, an http.RoundTripper) dials nothing;
// constructing one does, so they count only where a value is built: a
// composite literal, new(T), or a by-value declaration.
var typeSelectors = setOf("Client", "Transport", "Dialer", "Resolver")

func setOf(names ...string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

// scanSource returns "import/path.Selector" findings for one file's source.
// rel is the slash path used for allowlist and Public-constructor checks.
func scanSource(rel string, src []byte) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, err
	}
	var found []string
	names := map[string]string{} // local name -> import path
	for _, imp := range file.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		isNetguard := strings.HasSuffix(path, "/internal/netguard")
		isNettest := strings.HasSuffix(path, "/internal/netguard/nettest")
		_, watched := forbiddenSelectors[path]
		if !watched && !isNetguard && !isNettest {
			continue
		}
		if imp.Name != nil && imp.Name.Name == "." {
			found = append(found, path+".dot-import")
			continue
		}
		if isNettest {
			found = append(found, "netguard/nettest:production import")
			continue
		}
		local := filepath.Base(path)
		if path == "github.com/gorilla/websocket" || path == "golang.org/x/net/websocket" {
			local = "websocket"
		}
		if imp.Name != nil {
			local = imp.Name.Name
		}
		names[local] = path
	}
	usesPublic, handlesError := false, false
	built := map[*ast.SelectorExpr]bool{}
	websocketConfigs := map[string]bool{}
	guardedTransports := map[string]bool{}
	rememberConstructor := func(lhs ast.Expr, rhs ast.Expr) {
		id, ok := lhs.(*ast.Ident)
		if !ok {
			return
		}
		path, name, ok := constructorCall(rhs, names)
		if !ok {
			return
		}
		if path == "golang.org/x/net/websocket" && name == "NewConfig" {
			websocketConfigs[id.Name] = true
		}
		if strings.HasSuffix(path, "/internal/netguard") && setOf("TrustedTransport", "LoopbackTransport", "LocalTransport")[name] {
			guardedTransports[id.Name] = true
		}
	}
	markBuilt := func(e ast.Expr) {
		if sel, ok := e.(*ast.SelectorExpr); ok {
			built[sel] = true
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			if !setsTransport(n, names) {
				markBuilt(n.Type)
			}
		case *ast.CallExpr:
			if fn, ok := n.Fun.(*ast.Ident); ok && fn.Name == "new" && len(n.Args) == 1 {
				markBuilt(n.Args[0])
			}
		case *ast.ValueSpec:
			markBuilt(n.Type)
			for i, rhs := range n.Values {
				if i < len(n.Names) {
					rememberConstructor(n.Names[i], rhs)
				}
			}
		case *ast.Field:
			markBuilt(n.Type)
		case *ast.AssignStmt:
			for i, rhs := range n.Rhs {
				if i < len(n.Lhs) {
					rememberConstructor(n.Lhs[i], rhs)
				}
			}
		}
		return true
	})
	ast.Inspect(file, func(n ast.Node) bool {
		if assign, ok := n.(*ast.AssignStmt); ok {
			for _, lhs := range assign.Lhs {
				if sel, ok := lhs.(*ast.SelectorExpr); ok && sel.Sel.Name == "DialContext" {
					if id, ok := sel.X.(*ast.Ident); ok && guardedTransports[id.Name] {
						found = append(found, "netguard.Transport.DialContext:replaced")
					}
				}
			}
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if sel.Sel.Name == "DialContext" {
			if id, ok := sel.X.(*ast.Ident); ok && websocketConfigs[id.Name] {
				found = append(found, "golang.org/x/net/websocket.Config.DialContext")
			}
			if call, ok := sel.X.(*ast.CallExpr); ok {
				if path, name, ok := constructorCall(call, names); ok && path == "golang.org/x/net/websocket" && name == "NewConfig" {
					found = append(found, "golang.org/x/net/websocket.Config.DialContext")
				}
			}
		}
		id, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		path, ok := names[id.Name]
		if !ok {
			return true
		}
		if strings.HasSuffix(path, "/internal/netguard") {
			switch {
			case publicConstructors[sel.Sel.Name]:
				usesPublic = true
			case sel.Sel.Name == "PublicDo" || sel.Sel.Name == "ErrorClass":
				handlesError = true
			case testOnlyHooks[sel.Sel.Name]:
				found = append(found, "netguard."+sel.Sel.Name+":test-only hook in non-test code")
			}
			return true
		}
		if forbiddenSelectors[path][sel.Sel.Name] {
			if typeSelectors[sel.Sel.Name] && !built[sel] {
				return true
			}
			found = append(found, path+"."+sel.Sel.Name)
		}
		return true
	})
	if usesPublic && !handlesError {
		found = append(found, "netguard.Public*:without PublicDo or ErrorClass")
	}
	sort.Strings(found)
	return dedupe(found), nil
}

func constructorCall(expr ast.Expr, names map[string]string) (string, string, bool) {
	call, ok := expr.(*ast.CallExpr)
	if !ok {
		return "", "", false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", "", false
	}
	id, ok := sel.X.(*ast.Ident)
	if !ok || names[id.Name] == "" {
		return "", "", false
	}
	return names[id.Name], sel.Sel.Name, true
}

// setsTransport reports whether lit is an http.Client literal that names its
// Transport. Such a client dials only through that transport, and a
// transport built by hand is flagged on its own, so the literal wraps a
// netguard transport (a size cap, a header rewrite) rather than bypassing it.
func setsTransport(lit *ast.CompositeLit, names map[string]string) bool {
	sel, ok := lit.Type.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Client" {
		return false
	}
	if id, ok := sel.X.(*ast.Ident); !ok || names[id.Name] != "net/http" {
		return false
	}
	for _, elt := range lit.Elts {
		if kv, ok := elt.(*ast.KeyValueExpr); ok {
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Transport" {
				value, nilTransport := kv.Value.(*ast.Ident)
				return !nilTransport || value.Name != "nil"
			}
		}
	}
	return false
}

func dedupe(in []string) []string {
	var out []string
	for i, s := range in {
		if i == 0 || s != in[i-1] {
			out = append(out, s)
		}
	}
	return out
}

// violations drops allowlisted findings and returns the rest as
// "file: finding" lines.
func violations(rel string, found []string) []string {
	var out []string
	for _, f := range found {
		if _, ok := allowlist[rel][f]; ok {
			continue
		}
		out = append(out, rel+": "+f)
	}
	return out
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("go.mod not found above the test directory")
		}
		dir = parent
	}
}

// skippedDirs are not the node's own code or are netguard itself.
func skippedDir(rel string) bool {
	switch {
	case rel == "internal/netguard", rel == "internal/netguard/nettest":
		return false
	case strings.HasPrefix(rel, "internal/netguard/"):
		return true // the package that owns the dials
	case rel == ".git" || rel == ".claude" || rel == "docs" || rel == "vendor" || rel == "graft":
		return true
	case strings.HasPrefix(rel, ".codex") || strings.HasPrefix(rel, "testdata"):
		return true
	}
	return false
}

func TestNoOutboundCallBypassesNetguard(t *testing.T) {
	root := repoRoot(t)
	var bad []string
	used := map[string]map[string]bool{}
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			if rel != "." && skippedDir(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasPrefix(rel, "internal/netguard/") && !strings.HasPrefix(rel, "internal/netguard/nettest/") {
			return nil
		}
		if !strings.HasSuffix(rel, ".go") || strings.HasSuffix(rel, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		found, err := scanSource(rel, src)
		if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
		for _, f := range found {
			if used[rel] == nil {
				used[rel] = map[string]bool{}
			}
			used[rel][f] = true
		}
		bad = append(bad, violations(rel, found)...)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(bad) > 0 {
		t.Fatalf("outbound calls that bypass netguard (use netguard.TrustedClient, LoopbackClient, a Dialer or PublicDo, or add a reviewed allowlist entry with a reason):\n  %s",
			strings.Join(bad, "\n  "))
	}
	// A stale allowlist entry hides nothing today but would excuse a
	// future violation: every entry must still match a real use.
	for rel, entries := range allowlist {
		for finding, reason := range entries {
			if strings.TrimSpace(reason) == "" {
				t.Errorf("allowlist entry %s %s has no reason", rel, finding)
			}
			if !used[rel][finding] {
				t.Errorf("allowlist entry %s %s no longer matches any use; remove it", rel, finding)
			}
		}
	}
}
