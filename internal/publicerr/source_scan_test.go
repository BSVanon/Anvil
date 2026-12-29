package publicerr

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// errorBodyAllowlist contains the remaining function-level detail sites. Each
// reason states why no anonymous public route serializes that detail.
var errorBodyAllowlist = map[string]string{
	"api/handlers.go:handleNodePublish":                                                    "POST /node/publish is operator-only",
	"api/handlers.go:handleDeleteData":                                                     "DELETE /data is operator-only",
	"api/handlers.go:handleOverlayRegister":                                                "POST /overlay/register is operator-only",
	"api/handlers.go:handleOverlayDeregister":                                              "POST /overlay/deregister is operator-only",
	"api/handlers_mempool.go:handleAddWatch":                                               "POST /mempool/watch is operator-only",
	"api/handlers_mempool.go:handleRemoveWatch":                                            "DELETE /mempool/watch is operator-only",
	"wallet/invoice_handlers.go:handleInvoice":                                             "POST /wallet/invoice is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/invoice_handlers.go:handleGetInvoice":                                          "GET /wallet/invoice/{id} is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/send_handlers.go:handleSend":                                                   "POST /wallet/send is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/send_handlers.go:handleInternalize":                                            "POST /wallet/internalize is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/wallet.go:handleListOutputs":                                                   "GET /wallet/outputs is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/send_handlers.go:handleScan":                                                   "POST /wallet/scan is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/create_action_handler.go:handleCreateAction":                                   "POST /wallet/create-action is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/send_handlers.go:handleSignAction":                                             "POST /wallet/sign-action is wrapped with requireAuth in NodeWallet.RegisterRoutes",
	"wallet/send_response.go:writeActionError":                                             "wallet action errors are written only by operator-authenticated wallet handlers; no public route calls this helper",
	"wallet/reconcile_persist_runtime.go:readPersistenceGeneration":                        "the generation read error stays in the reconciler's internal read result, which only decides restore or invalidation and is logged; no route or snapshot serializes it",
	"api/brc121.go:startBRC121":                                                            "setup detail is shown only in the operator-authenticated BRC-121 stats view; no public route serializes it",
	"api/private_home_reconcile.go:ReconcilePrivateHomeAdmissions":                         "startup reconciliation errors are returned to the daemon logger; no public route serializes them",
	"headers/window.go:loadRuleWindow":                                                     "the internal storeDamage error is mapped by recordDamage before public status serialization",
	"headers/sync.go:recordFailure":                                                        "raw sync detail is internal state; public status maps a copy through headers.PublicErrorText before serialization",
	"messaging/privatehome_store.go:ApplyBatch":                                            "per-record errors are consumed by gossip admission and no public route serializes them",
	"netguard/guard.go:Read":                                                               "the sticky read error is internal transport state and no public route serializes it",
	"overlay/interop/dispatchers/brc31_handshake.go:Run":                                   "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/interop/dispatchers/brc31_handshake.go:runPhase1HTTP":                         "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/interop/dispatchers/brc31_handshake.go:runSchema_PubKeyHex":                   "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/interop/dispatchers/brc31_handshake.go:runSchema_RequestIDLength":             "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/interop/dispatchers/brc31_structural.go:runStructural_BadSignature":           "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/interop/dispatchers/brc31_structural.go:runStructural_CertificateTimeout":     "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/interop/dispatchers/brc31_structural.go:runStructural_MissingSignature":       "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/interop/dispatchers/brc31_structural.go:runStructural_ReplayPrevention":       "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/interop/dispatchers/brc31_structural.go:runStructural_ResponseSigningFailure": "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/interop/dispatchers/overlay_submit.go:Run":                                    "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/interop/dispatchers/topicmanagement.go:Run":                                   "conformance diagnostics are CLI output from anvil-conformance, not public HTTP state",
	"overlay/legacyshim/guarded.go:runSubmit":                                              "the internal submit error is mapped to fixed wording before the public route writes a response",
	"spendwatch/providers.go:ask":                                                          "provider errors stay in the verifier's private reply state and no public route serializes them",
	"spendwatch/providers.go:verify":                                                       "the goroutine result is internal verifier coordination and no public route serializes it",
	"txrelay/arc_kind.go:doRequest":                                                        "transport errors stay in relay attempt state and public handlers map them to fixed wording",
	"txrelay/arc_kind.go:submitARC":                                                        "ARC parse errors stay in relay attempt state and public handlers map them to fixed wording",
	"txrelay/broadcast.go:arcBroadcastResult":                                              "the ARC failure detail is internal relay result state: /broadcast answers fixed wording (api/handlers_broadcast.go), overlay propagation only logs it (txrelay/sdk_propagation.go), and the node wallet's operator-only answer bounds it (wallet/services.go)",
	"txrelay/sdk_adapter.go:BroadcastCtx":                                                  "installed in the overlay engine by cmd/anvil/overlay_wire.go; public handlers map broadcast failures to fixed wording",
	"txrelay/submit_input.go:makeSubmitInput":                                              "transaction parse errors stay in relay input state and public handlers map them to fixed wording",
	"txsource/proof_each.go:fetchProofEach":                                                "provider proof reasons are combined into an internal fetch error and no public route serializes the slice",
	"spv/fetcher_probe.go:arcTxAnswer":                                                     "a per-source probe answer's Err goes only to the node wallet's reconciler and status service (wallet/reconcile_evidence.go, wallet/services_status_probe.go), which read it as a fault flag; no public route serializes it",
	"spv/fetcher_probe.go:wocTxAnswer":                                                     "a per-source probe answer's Err goes only to the node wallet's reconciler and status service (wallet/reconcile_evidence.go, wallet/services_status_probe.go), which read it as a fault flag; no public route serializes it",
	"txrelay/arc_status_strict.go:walkStatus":                                              "the walk error is the one QueryStatusContext returned before the walk was shared with the strict query, unchanged; its callers keep it in internal fetch state or the wallet's probe answer, and no public route serializes it",
	"wallet/scanner.go:scanAddress":                                                        "scan detail is returned only by operator-authenticated /wallet/scan; no public route serializes it",
	"wallet/scanner_spent_check.go:spentCheckFailed":                                       "scan detail is returned only by operator-authenticated /wallet/scan; no public route serializes it",
	"wallet/scanner_prepare.go:insert":                                                     "scan detail is returned only by operator-authenticated /wallet/scan; no public route serializes it",
	"gateway/ipcert.go:NewIPCertManager":                                                   "the IP certificate state-file read error is kept only for the gateway log; no route serializes it",
	"gateway/ipcert.go:renew":                                                              "IP certificate issuance errors go only to the gateway log and <data_dir>/acme-ip/state.json, read by the root-only terminal doctor; structured doctor reports the closed renewal-error codes; no public route serializes them",
	"gateway/ipcert.go:saveIssued":                                                         "IP certificate write errors go only to the gateway log and <data_dir>/acme-ip/state.json, read by the root-only terminal doctor; structured doctor reports the closed renewal-error codes; no public route serializes them",
}

type scannedSource struct {
	rel          string
	pkg          string
	file         *ast.File
	imports      map[string]string
	dotPublicErr bool
}

var scannedImports = map[string]string{
	"github.com/BSVanon/Anvil/internal/publicerr": "publicerr",
	"fmt":           "fmt",
	"errors":        "errors",
	"net/http":      "http",
	"encoding/json": "json",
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
		catalog.imports = source.imports
		if source.dotPublicErr {
			t.Errorf("%s dot-imports publicerr; use a named import so public calls remain auditable", source.rel)
		}
		for _, site := range unsafePackagePublicErrNewSites(source, catalog) {
			t.Errorf("%s:%d package scope calls publicerr.New with a non-constant message", source.rel, fset.Position(site.Pos()).Line)
		}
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
		source := scannedSource{rel: rel, pkg: filepath.ToSlash(filepath.Dir(rel)), file: file, imports: make(map[string]string)}
		for _, spec := range file.Imports {
			importPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return err
			}
			canonical, monitored := scannedImports[importPath]
			if !monitored {
				continue
			}
			name := canonical
			if spec.Name != nil {
				name = spec.Name.Name
			}
			if name == "." && canonical == "publicerr" {
				source.dotPublicErr = true
				continue
			}
			if name != "_" {
				source.imports[name] = canonical
			}
		}
		sources = append(sources, source)
		return nil
	})
	return sources, err
}

func TestBRC121WordingRequiresFixedResults(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "refusal.go", `package api
const code = "PAYMENT_KEPT"
func (r *brc121Refusal) wording() (string, string) {
	if r.cause != nil {
		return code, r.cause.Error()
	}
	return code, "fixed"
}

`, 0)
	if err != nil {
		t.Fatal(err)
	}
	catalog := buildScanCatalog([]scannedSource{{pkg: "api", file: file}})
	sites := unsafePublicMessageSites("api", file.Decls[1].(*ast.FuncDecl), catalog)
	if len(sites) != 1 || fset.Position(sites[0].Pos()).Line != 5 {
		t.Fatalf("expected the error-derived wording to be the only finding: %v", sites)
	}
}

func TestBRC121BareReturnRequiresFixedResults(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "refusal.go", `package api
func (r *brc121Refusal) wording() (code, description string) {
	code, description = "PAYMENT_KEPT", "fixed"
	if r.cause != nil {
		description = r.cause.Error()
	}
	return
}
`, 0)
	if err != nil {
		t.Fatal(err)
	}
	catalog := buildScanCatalog([]scannedSource{{pkg: "api", file: file}})
	sites := unsafePublicMessageSites("api", file.Decls[0].(*ast.FuncDecl), catalog)
	if len(sites) != 1 || fset.Position(sites[0].Pos()).Line != 5 {
		t.Fatalf("expected the error assignment to the named description to be the only finding: %v", sites)
	}
}
