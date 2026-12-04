package api

import (
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/mempool"
	"github.com/BSVanon/Anvil/internal/overlay"
)

// paymentWrappers are the route wrappers that put a handler behind the payment
// gate, so the route can answer 402 and must be priced in /.well-known/x402.
var paymentWrappers = map[string]bool{"openRead": true, "authOrPay": true, "authOrPayBinary": true}

// freeWrappers are wrappers known not to take payment. A handler built only
// from these (or a bare handler or function literal) is classified as free.
var freeWrappers = map[string]bool{
	"cors": true, "openPublic": true, "requireAuth": true, "requireAuthSSE": true,
	"messageboxRateLimit": true, "brc31CORS": true,
}

// unclassifiedAllowed lists the Handle/HandleFunc calls the scan cannot
// classify today, as "file|pattern expression", each with the reason it is not
// a paid route. Anything else the scan cannot classify fails the test: a new
// route must be written so the scan can read it, or be added here with a reason.
var unclassifiedAllowed = map[string]string{
	"admin_auth.go|\"/admin\"":                                "operator routes behind operator auth",
	"admin_auth.go|\"/admin/\"":                               "operator routes behind operator auth",
	"brc31_member_gasp.go|\"/member/requestSyncResponse\"":    "BRC-31 mutual auth between members, not payment",
	"brc31_member_gasp.go|\"/member/requestForeignGASPNode\"": "BRC-31 mutual auth between members, not payment",
	"certgate.go|\"/gateway/sites\"":                          "certificate-gated gateway routes, not payment",
	"certgate.go|\"/gateway/sites/\"":                         "certificate-gated gateway routes, not payment",
	"brc31_messagebox.go|\"/.well-known/auth\"":               "BRC-31 handshake and authenticated messagebox",
	"brc31_messagebox.go|\"/sendMessage\"":                    "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|\"/listMessages\"":                   "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|\"/acknowledgeMessage\"":             "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|\"/messages/session\"":               "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|\"/permissions/quote\"":              "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|\"/admin\"":                          "operator routes behind BRC-31 or operator auth",
	"brc31_messagebox.go|\"/admin/\"":                         "operator routes behind BRC-31 or operator auth",
	"brc31_messagebox.go|\"/messages/home\"":                  "BRC-31 authenticated messagebox",
	"brc31_messagebox.go|pattern":                             "helper that mounts an already-chosen pattern on the BRC-31 sub-mux",
	"queue_owner.go|\"/queues/create\"":                       "BRC-31 authenticated queue owner route, not payment",
	"queue_owner.go|\"/queues/rotate\"":                       "BRC-31 authenticated queue owner route, not payment",
	"queue_owner.go|\"/queues/revoke\"":                       "BRC-31 authenticated queue owner route, not payment",
	"queue_owner.go|\"/queues/list\"":                         "BRC-31 authenticated queue owner route, not payment",
	"queue_owner.go|\"/queues/options\"":                      "BRC-31 authenticated queue owner route, not payment",
	"pool_owner.go|\"/pools/create\"":                         "BRC-31 authenticated pool owner route, not payment",
	"pool_owner.go|\"/pools/publish\"":                        "BRC-31 authenticated pool owner route, not payment",
	"pool_owner.go|\"/pools/list\"":                           "BRC-31 authenticated pool owner route, not payment",
	"pool_owner.go|\"/pools/remove\"":                         "BRC-31 authenticated pool owner route, not payment",
	"pool_owner.go|\"/pools/delete\"":                         "BRC-31 authenticated pool owner route, not payment",
	"pool_owner.go|\"/pools/fallback\"":                       "BRC-31 authenticated pool owner route, not payment",
	"feed_owner.go|\"/feeds/create\"":                         "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/list\"":                           "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/delete\"":                         "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/issue\"":                          "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/revoke\"":                         "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/rotate\"":                         "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/members\"":                        "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/post\"":                           "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/posts\"":                          "BRC-31 authenticated feed owner route, not payment",
	"feed_owner.go|\"/feeds/unpost\"":                         "BRC-31 authenticated feed owner route, not payment",
	"cors_preflight.go|pattern":                               "test probe that checks a pattern's CORS preflight, serves nothing",
}

type paidRoute struct{ method, path string }

// scanRoutes classifies every Handle/HandleFunc call with two arguments in one
// source file. A call is paid when its handler expression contains a payment
// wrapper call, free when it is a bare handler, a function literal or built
// only from known free wrappers, and unclassified otherwise (a non-literal
// pattern, a handler held in a variable, or an unknown wrapper). Unclassified
// calls come back as "file|pattern expression".
func scanRoutes(fset *token.FileSet, name string, src []byte) (paid []paidRoute, unclassified []string, err error) {
	file, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		return nil, nil, err
	}
	text := func(n ast.Node) string {
		return string(src[fset.Position(n.Pos()).Offset:fset.Position(n.End()).Offset])
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
			return true
		}
		key := filepath.Base(name) + "|" + text(call.Args[0])
		lit, isLit := call.Args[0].(*ast.BasicLit)
		kind := handlerKind(call.Args[1])
		if kind == "paid" && isLit && lit.Kind == token.STRING {
			pattern, _ := strconv.Unquote(lit.Value)
			if method, path, ok := strings.Cut(pattern, " "); ok {
				paid = append(paid, paidRoute{method, path})
			} else {
				paid = append(paid, paidRoute{"*", pattern})
			}
			return true
		}
		if kind == "free" && isLit && lit.Kind == token.STRING {
			return true
		}
		unclassified = append(unclassified, key)
		return true
	})
	return paid, unclassified, nil
}

// handlerKind returns "paid", "free" or "unknown" for a handler expression.
func handlerKind(expr ast.Expr) string {
	paid, known := false, false
	ast.Inspect(expr, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
				if paymentWrappers[sel.Sel.Name] {
					paid = true
				}
				if freeWrappers[sel.Sel.Name] {
					known = true
				}
			}
			if id, ok := call.Fun.(*ast.Ident); ok && freeWrappers[id.Name] {
				known = true
			}
		}
		return true
	})
	switch {
	case paid:
		return "paid"
	case known:
		return "free"
	}
	switch expr.(type) {
	case *ast.FuncLit, *ast.SelectorExpr:
		return "free" // a bare function literal or method value is not gated by payment
	}
	return "unknown"
}

// paidRoutesFromSource scans every non-test source file in the package. It
// fails on any call it cannot classify that is not in unclassifiedAllowed, and
// on an allowlist entry that no longer matches a call.
func paidRoutesFromSource(t *testing.T) []paidRoute {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var routes []paidRoute
	fset := token.NewFileSet()
	seen := map[string]bool{}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		paid, unclassified, err := scanRoutes(fset, name, src)
		if err != nil {
			t.Fatal(err)
		}
		routes = append(routes, paid...)
		for _, key := range unclassified {
			seen[key] = true
			if _, ok := unclassifiedAllowed[key]; !ok {
				t.Errorf("route scan cannot classify %s: use a string-literal pattern and a payment or free wrapper call, or add it to unclassifiedAllowed with a reason", key)
			}
		}
	}
	for key := range unclassifiedAllowed {
		if !seen[key] {
			t.Errorf("unclassifiedAllowed entry %q matches no route call; remove it", key)
		}
	}
	sort.Slice(routes, func(i, j int) bool { return routes[i].path+routes[i].method < routes[j].path+routes[j].method })
	return routes
}

type listedEndpoint struct {
	Price  float64 `json:"price"`
	Varies bool    `json:"price_varies"`
	Note   string  `json:"note"`
}

// catalogAliases maps a route pattern path to the path the catalog uses for it
// when the two differ.
var catalogAliases = map[string]string{"/content/{origin}": "/content/{txid}_{vout}"}

func discoveryEndpoints(t *testing.T, srv *Server) map[string]listedEndpoint {
	t.Helper()
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/.well-known/x402", nil))
	var body struct {
		Endpoints []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
			listedEndpoint
		} `json:"endpoints"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	out := map[string]listedEndpoint{}
	for _, e := range body.Endpoints {
		out[e.Method+" "+e.Path] = e.listedEndpoint
	}
	return out
}

// catalogGaps lists each paid route that is missing from listed, listed with a
// price other than the one the gate charges, listed though the server does not
// serve it, or lacking the price-may-vary marker when its price can vary.
func catalogGaps(srv *Server, routes []paidRoute, listed map[string]listedEndpoint) []string {
	var gaps []string
	for _, r := range routes {
		path := r.path
		if alias, ok := catalogAliases[path]; ok {
			path = alias
		}
		entry, ok := listed[r.method+" "+path]
		if !paidRouteServed(srv, r.method, r.path) {
			if ok {
				gaps = append(gaps, "unserved but listed: "+r.method+" "+r.path)
			}
			continue
		}
		if !ok {
			gaps = append(gaps, "missing: "+r.method+" "+r.path)
			continue
		}
		want := 0
		if srv.paymentGate != nil {
			want = srv.paymentGate.priceForPath(r.path)
		}
		if int(entry.Price) != want {
			gaps = append(gaps, "price: "+r.method+" "+r.path+" lists "+strconv.Itoa(int(entry.Price))+", gate charges "+strconv.Itoa(want))
		}
		if priceMayVary(r.path) && (!entry.Varies || entry.Note == "") {
			gaps = append(gaps, "varies: "+r.method+" "+r.path+" has no price-may-vary marker")
		}
	}
	return gaps
}

// catalogServer is a server that serves every conditional route.
func catalogServer(t *testing.T, priced bool) *Server {
	srv := testServer(t)
	srv.watcher = &mempool.Watcher{}
	dir, err := overlay.NewDirectory(filepath.Join(t.TempDir(), "overlay"))
	if err != nil {
		t.Fatal(err)
	}
	srv.overlayDir = dir
	if priced {
		srv.paymentGate = NewPaymentGate(PaymentGateConfig{
			PriceSats: 100, PayeeScriptHex: testPayeeScript(t),
			EndpointPrices: map[string]int{"/data": 7, "/broadcast": 9},
		})
	}
	return srv
}

// Every route mounted behind a payment wrapper that the server serves is
// listed in /.well-known/x402 with the price the gate would charge for it.
func TestX402CatalogListsEveryPaidRoute(t *testing.T) {
	routes := paidRoutesFromSource(t)
	if len(routes) < 8 {
		t.Fatalf("route scan found only %d paid routes; the scan is broken", len(routes))
	}
	for _, priced := range []bool{false, true} {
		srv := catalogServer(t, priced)
		for _, route := range routes {
			if !paidRouteServed(srv, route.method, route.path) {
				t.Errorf("%s %s is not served by the all-routes test server", route.method, route.path)
			}
		}
		for _, gap := range catalogGaps(srv, routes, discoveryEndpoints(t, srv)) {
			t.Errorf("%s (priced gate: %v)", gap, priced)
		}
	}
}

// The catalog test fails when a paid route is left out, mispriced, listed
// without being served, or missing the price-may-vary marker.
func TestX402CatalogTestCatchesAGap(t *testing.T) {
	srv := catalogServer(t, true)
	routes := append(paidRoutesFromSource(t), paidRoute{"GET", "/left/out"})
	listed := discoveryEndpoints(t, srv)
	listed["POST /data"] = listedEndpoint{Price: 1, Varies: true, Note: "n"}
	delete(listed, "GET /topics/{topic...}")
	listed["GET /headers/range"] = listedEndpoint{}
	srv.watcher = nil
	gaps := strings.Join(catalogGaps(srv, routes, listed), "; ")
	for _, want := range []string{"missing: GET /left/out", "price: POST /data", "missing: GET /topics/{topic...}", "unserved but listed: GET /mempool/watch"} {
		if !strings.Contains(gaps, want) {
			t.Errorf("gaps lack %q: %s", want, gaps)
		}
	}
	listed["GET /data/subscribe"] = listedEndpoint{Price: 100}
	if gaps := strings.Join(catalogGaps(srv, routes, listed), "; "); !strings.Contains(gaps, "varies: GET /data/subscribe") {
		t.Errorf("gaps lack the price-may-vary check: %s", gaps)
	}
}

// A route the server does not serve is not listed, and the catalog agrees with
// the services block of /.well-known/anvil.
func TestX402CatalogOmitsRoutesTheServerDoesNotServe(t *testing.T) {
	srv := catalogServer(t, false)
	srv.watcher = nil
	srv.envelopeStore = nil
	srv.overlayDir = nil
	listed := discoveryEndpoints(t, srv)
	for key := range listed {
		for _, prefix := range []string{"GET /mempool/watch", "GET /topics", "GET /identity/", "GET /data ", "POST /data", "GET /overlay/lookup"} {
			if strings.HasPrefix(key+" ", prefix) && key != "GET /data/subscribe" {
				t.Errorf("unserved route %q is listed", key)
			}
		}
	}
	if _, ok := listed["GET /data/subscribe"]; !ok {
		t.Error("GET /data/subscribe is served without an envelope store and must stay listed")
	}
	services := manifestServices(t, srv)
	if services["mempool_watch"]["enabled"] != false || services["data_feeds"]["enabled"] != false {
		t.Errorf("services = %v", services)
	}
	srv.watcher = &mempool.Watcher{}
	if _, ok := discoveryEndpoints(t, srv)["GET /mempool/watch"]; !ok {
		t.Error("GET /mempool/watch is not listed with a watcher")
	}
	if services := manifestServices(t, srv); services["mempool_watch"]["enabled"] != true {
		t.Errorf("services = %v", services)
	}
}

// A templated or per-topic route says its price may vary, because the gate
// reads EndpointPrices by the concrete request path.
func TestX402CatalogMarksVaryingPrices(t *testing.T) {
	srv := catalogServer(t, true)
	listed := discoveryEndpoints(t, srv)
	for _, key := range []string{"GET /topics/{topic...}", "GET /identity/{pubkey}", "GET /tx/{txid}/beef", "GET /data", "POST /data", "GET /data/subscribe"} {
		entry, ok := listed[key]
		if !ok || !entry.Varies || entry.Note == "" {
			t.Errorf("%s = %+v (listed %v), want price_varies and a note", key, entry, ok)
		}
	}
	for _, key := range []string{"GET /status", "POST /broadcast", "GET /headers/range"} {
		if listed[key].Varies {
			t.Errorf("%s is a fixed-path route but is marked as varying", key)
		}
	}
	// The gate does charge a concrete path by its own price.
	if got := srv.paymentGate.priceForPath("/data"); got != 7 {
		t.Fatalf("data price = %d", got)
	}
}

// The route scan flags what it cannot classify, and reads the shapes it can.
func TestRouteScanFixture(t *testing.T) {
	src := `package api
func routes(s *Server, mux *Mux) {
	s.mux.HandleFunc("GET /a", s.openRead(f))
	mux.Handle("POST /b", s.authOrPay(f))
	s.mux.HandleFunc("GET /c", cors(f))
	s.mux.HandleFunc("GET /free", s.handleFree)
	h := s.openRead(f)
	s.mux.HandleFunc("GET /d", h)
	s.mux.Handle(pattern, s.openRead(f))
	s.mux.Handle("GET /e", mystery(f))
	mux.Handle("/f", s.tipCredential(f, s.authOrPayBinary(f)))
}`
	paid, unclassified, err := scanRoutes(token.NewFileSet(), "fixture.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	var gotPaid []string
	for _, r := range paid {
		gotPaid = append(gotPaid, r.method+" "+r.path)
	}
	if strings.Join(gotPaid, ",") != "GET /a,POST /b,* /f" {
		t.Errorf("paid = %v", gotPaid)
	}
	want := []string{`fixture.go|"GET /d"`, "fixture.go|pattern", `fixture.go|"GET /e"`}
	if strings.Join(unclassified, ",") != strings.Join(want, ",") {
		t.Errorf("unclassified = %v, want %v", unclassified, want)
	}
}
