package publicerr

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"
)

// errorBodyAllowlist contains the remaining detail-bearing response sites.
// Every one is protected by requireAuth, so only an operator can receive it.
var errorBodyAllowlist = map[string]string{
	"api/handlers.go:handleNodePublish":         "POST /node/publish is operator-only",
	"api/handlers.go:handleDeleteData":          "DELETE /data is operator-only",
	"api/handlers.go:handleOverlayRegister":     "POST /overlay/register is operator-only",
	"api/handlers.go:handleOverlayDeregister":   "POST /overlay/deregister is operator-only",
	"api/handlers_mempool.go:handleAddWatch":    "POST /mempool/watch is operator-only",
	"api/handlers_mempool.go:handleRemoveWatch": "DELETE /mempool/watch is operator-only",
	"wallet/wallet.go:handleInvoice":            "POST /wallet/invoice is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/wallet.go:handleGetInvoice":         "GET /wallet/invoice/{id} is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/wallet.go:handleSend":               "POST /wallet/send is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/wallet.go:handleInternalize":        "POST /wallet/internalize is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/wallet.go:handleListOutputs":        "GET /wallet/outputs is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/wallet.go:handleScan":               "POST /wallet/scan is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/wallet.go:handleCreateAction":       "POST /wallet/create-action is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/wallet.go:handleSignAction":         "POST /wallet/sign-action is wrapped with requireAuth in NodeWallet.RegisterRoutes",
}

type scannedSource struct {
	rel  string
	pkg  string
	file *ast.File
}

// TestPublicErrorBodiesDoNotUseErrorDetails walks every non-test Go file below
// internal. It discovers response-writing helpers from their ResponseWriter
// parameters, follows error-derived locals and helper return values, and also
// recognizes direct HTTP, fmt, io, JSON, SSE, and WebSocket writers.
func TestPublicErrorBodiesDoNotUseErrorDetails(t *testing.T) {
	fset := token.NewFileSet()
	sources, err := parseInternalSources(fset)
	if err != nil {
		t.Fatal(err)
	}
	catalog := buildScanCatalog(sources)
	seenAllowlist := make(map[string]bool, len(errorBodyAllowlist))
	for _, source := range sources {
		for _, decl := range source.file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			key := source.pkg + "/" + filepath.Base(source.rel) + ":" + fn.Name.Name
			for _, site := range unsafePublicMessageSites(source.pkg, fn, catalog) {
				if _, allowed := errorBodyAllowlist[key]; allowed {
					seenAllowlist[key] = true
					continue
				}
				t.Errorf("%s:%d %s writes or constructs an error-derived public message", source.rel, fset.Position(site.Pos()).Line, fn.Name.Name)
			}
		}
	}
	for key, reason := range errorBodyAllowlist {
		if strings.TrimSpace(reason) == "" {
			t.Errorf("error-body allowlist entry %q has no reason", key)
		}
		if !seenAllowlist[key] {
			t.Errorf("stale error-body allowlist entry %q (%s)", key, reason)
		}
	}
}

func parseInternalSources(fset *token.FileSet) ([]scannedSource, error) {
	internalRoot := filepath.Clean("..")
	var sources []scannedSource
	err := filepath.WalkDir(internalRoot, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			return nil
		}
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			return nil
		}
		rel, err := filepath.Rel(internalRoot, path)
		if err != nil {
			return err
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		sources = append(sources, scannedSource{
			rel:  rel,
			pkg:  filepath.ToSlash(filepath.Dir(rel)),
			file: file,
		})
		return nil
	})
	return sources, err
}
