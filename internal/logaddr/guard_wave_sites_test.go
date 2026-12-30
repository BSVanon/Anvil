package logaddr

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

type logSite struct {
	file, message string
}

// Each fixture selects the production log statement by its diagnostic. The
// taint scan separately checks its data flow from real callers.
var logSiteFixtures = []logSite{
	{"api/admin_site_scope.go", "gateway site scope report failed"},
	{"api/beef_refresh.go", "cached BEEF refresh failed"},
	{"api/beef_refresh.go", "failed to cache refreshed BEEF"},
	{"api/beef_refresh.go", "fetched BEEF invalid confidence"},
	{"api/beef_refresh.go", "refreshed BEEF was not SPV verified"},
	{"api/brc121_journal.go", "BRC-121 journal write failed"},
	{"api/brc121_journal.go", "BRC-121 journal delete failed"},
	{"api/brc121_refusal.go", "BRC-121 payment refused"},
	{"api/brc31_body_bound.go", "BRC-31 request body refused"},
	{"api/data_post.go", "invalid envelope JSON"},
	{"api/data_post.go", "envelope rejected"},
	{"api/data_post.go", "catalog dedup: removed older entries"},
	{"api/handlers.go", "catalog dedup: removed older entries"},
	{"api/handlers.go", "envelope query failed"},
	{"api/handlers.go", "overlay lookup failed"},
	{"api/handlers_beef.go", "BEEF fetch failed"},
	{"api/handlers_beef.go", "fetched BEEF validation failed"},
	{"api/handlers_beef.go", "failed to cache fetched BEEF"},
	{"api/handlers_broadcast.go", "failed to store BEEF"},
	{"api/handlers_broadcast.go", "mempool add failed"},
	{"api/handlers_broadcast.go", "parse broadcast BEEF for ARC failed"},
	{"api/handlers_broadcast.go", "ARC broadcast returned an error"},
	{"api/handlers_messaging.go", "invalid send message JSON"},
	{"api/handlers_messaging.go", "messagebox send failed"},
	{"api/handlers_messaging.go", "home resolution failed, treating recipient as unadvertised"},
	{"api/handlers_messaging.go", "invalid list messages JSON"},
	{"api/handlers_messaging.go", "messagebox list failed"},
	{"api/handlers_messaging.go", "invalid acknowledge message JSON"},
	{"api/handlers_messaging.go", "messagebox acknowledge failed"},
	{"api/handlers_messaging_canonical.go", "messagebox batch send failed"},
	{"api/handlers_private_home.go", "private home claim store failed"},
	{"api/handlers_status.go", "header range read failed"},
	{"api/handlers_status.go", "tx status lookup failed"},
	{"api/isolated_host_scope.go", "isolated content origin is unknown"},
	{"api/payment_refusal.go", "direct payment rejected"},
	{"api/payment_verify.go", "accepted direct payment could not be inserted into earnings"},
	{"api/pool_claim.go", "pool claim failed"},
	{"api/private_home_reconcile.go", "private home admission reconciliation failed"},
	{"api/queue_admin.go", "admin pool read failed"},
	{"api/queue_send.go", "queue send failed"},
	{"api/queue_toll.go", "queue quote failed"},
	{"api/storage_admin_actions.go", "storage request failed"},
	{"api/storage_routes.go", "storage request failed"},
	{"api/tip_credential.go", "broadcast not taken as a tip update"},
	{"api/token_gate.go", "invalid app token"},
	{"overlay/canonical/submit.go", "canonical overlay submit failed"},
	{"overlay/discover.go", "discovered SHIP peer"},
	{"overlay/federation/advertiser_revoke.go", "federation: advertiser: skipping advertisement with no BEEF"},
	{"overlay/legacyshim/public_errors.go", "legacy overlay request failed"},
	{"overlay/legacyshim/public_errors.go", "legacy overlay request refused"},
	{"overlay/legacyshim/responses.go", "message"},
	{"overlay/lookups/uhrp.go", "uhrp lookup: skipping corrupt record in outpoint lookup"},
	{"overlay/lookups/uhrp_filter.go", "uhrp lookup: skipping corrupt record in hash scan"},
	{"overlay/lookups/uhrp_filter.go", "uhrp lookup: skipping corrupt record in list scan"},
	{"overlay/peerhygiene/peerhygiene.go", "overlay peer backed off after repeated lookup failures"},
	{"overlay/routeguard/body.go", "request body admission failed"},
	{"overlay/routeguard/body.go", "request body read timed out"},
	{"overlay/routeguard/body.go", "request body read failed"},
	{"overlay/storage/aux.go", "storage: skipping every ancillary BEEF; its subject could not be copied before merging them in"},
	{"overlay/storage/aux.go", "storage: skipping an ancillary BEEF that cannot be merged"},
	{"overlay/storage/record_load.go", "storage: output has unparseable or unnormalizable BEEF, skipping from hydration"},
	{"overlay/topics/logging.go", "overlay: skipped output during topic admission"},
	{"overlay/v3engine/aggregate.go", "lookup: cannot aggregate the answer, answering with each output's own BEEF"},
	{"overlay/v3engine/aggregate.go", "lookup: skipping an answer output whose BEEF cannot be parsed"},
	{"overlay/v3engine/public_errors.go", "overlay request failed"},
	{"overlay/v3engine/public_errors.go", "overlay request refused"},
}

func TestLogPrivacySiteFixtures(t *testing.T) {
	checkLogSites(t, logSiteFixtures, checkFixtureLogFields)
}

func checkLogSites(t *testing.T, sites []logSite, check func(*testing.T, *ast.CallExpr, logSite, *token.FileSet)) {
	t.Helper()
	_, source, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(source), "..")
	files := make(map[string]*ast.File)
	positions := token.NewFileSet()
	for _, site := range sites {
		file := files[site.file]
		if file == nil {
			var err error
			file, err = parser.ParseFile(positions, filepath.Join(root, site.file), nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			files[site.file] = file
		}
		t.Run(site.file+"/"+site.message, func(t *testing.T) {
			count := 0
			ast.Inspect(file, func(node ast.Node) bool {
				call, ok := node.(*ast.CallExpr)
				if !ok {
					return true
				}
				index := fixtureLogMessageIndex(call)
				if index >= 0 && index < len(call.Args) && fixtureLogLabel(call.Args[index]) == site.message {
					count++
					check(t, call, site, positions)
				}
				return true
			})
			if count == 0 {
				t.Fatal("log statement missing")
			}
		})
	}
}

func fixtureLogMessageIndex(call *ast.CallExpr) int {
	if id, ok := call.Fun.(*ast.Ident); ok && (id.Name == "logf" || id.Name == "fatalf" || id.Name == "fatalError" || id.Name == "fatalConfigError") {
		return 0
	}
	if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "warnStartupError" {
		return 1
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return -1
	}
	switch sel.Sel.Name {
	case "Debug", "Info", "Warn", "Error", "Print", "Printf", "Sprintf", "logf", "debug", "warn", "warnf":
		return 0
	case "DebugContext", "InfoContext", "WarnContext", "ErrorContext", "Fprintf":
		return 1
	case "Log":
		return 2
	case "WarnLookup":
		if fixtureLogLabel(sel.X) == "lookupguard" {
			return 1
		}
	}
	return -1
}

func fixtureLogLabel(expr ast.Expr) string {
	switch expr := expr.(type) {
	case *ast.BasicLit:
		value, _ := strconv.Unquote(expr.Value)
		return value
	case *ast.Ident:
		return expr.Name
	default:
		return ""
	}
}

func checkFixtureLogFields(t *testing.T, call *ast.CallExpr, site logSite, positions *token.FileSet) {
	t.Helper()
	pos := positions.Position(call.Pos())
	msg := fixtureLogMessageIndex(call)
	fields := call.Args[msg+1:]
	if len(fields)%2 != 0 {
		t.Fatalf("%s: expected key/value pairs", pos)
	}
	for i := 0; i < len(fields); i += 2 {
		field := fixtureLogLabel(fields[i])
		if msg == 1 && field != "error_class" {
			t.Errorf("%s: unexpected lookup diagnostic field %q", pos, field)
			continue
		}
		switch field {
		case "error_class":
			errClass, ok := fields[i+1].(*ast.CallExpr)
			if ok {
				sel, ok := errClass.Fun.(*ast.SelectorExpr)
				if ok && fixtureLogLabel(sel.X) == "netguard" && sel.Sel.Name == "ErrorClass" {
					continue
				}
			}
		case "status", "removed", "output", "outputs", "outputIndex", "output_index",
			"position", "code", "operation", "backoff_until", "failures_so_far":
			continue
		case "topic":
			if site.file == "overlay/topics/logging.go" {
				continue // The taint scan checks its callers' fixed topic labels.
			}
		case "stack":
			// Panic frames with their argument words withheld, as logaddr.PanicStack writes them.
			if call, ok := fields[i+1].(*ast.CallExpr); ok {
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && fixtureLogLabel(sel.X) == "logaddr" && sel.Sel.Name == "PanicStack" {
					continue
				}
			}
		}
		t.Errorf("%s: unexpected diagnostic field %q", pos, field)
	}
}
