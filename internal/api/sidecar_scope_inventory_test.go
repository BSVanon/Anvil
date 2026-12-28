package api

import (
	"bytes"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/BSVanon/Anvil/internal/channels"
	"github.com/BSVanon/Anvil/internal/messaging"
	"github.com/BSVanon/Anvil/internal/overlay/legacyshim"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/BSVanon/Anvil/internal/sidecar"
	nodewallet "github.com/BSVanon/Anvil/internal/wallet"
)

// ServeMux has no public enumeration method. Read its routing tree after all
// registrations so this test also sees dynamic registrations and both map
// layouts. A change to net/http's representation must fail the inventory test.
func allMuxPatterns(t *testing.T, mux *http.ServeMux) []string {
	t.Helper()
	root := reflect.ValueOf(mux).Elem().FieldByName("tree")
	if !root.IsValid() {
		t.Fatal("update ServeMux inventory for this Go version")
	}
	var patterns []string
	var visit func(reflect.Value)
	visit = func(node reflect.Value) {
		if p := node.FieldByName("pattern"); !p.IsNil() {
			patterns = append(patterns, p.Elem().FieldByName("str").String())
		}
		for _, name := range []string{"multiChild", "emptyChild"} {
			if child := node.FieldByName(name); !child.IsNil() {
				visit(child.Elem())
			}
		}
		children := node.FieldByName("children")
		list := children.FieldByName("s")
		for i := 0; i < list.Len(); i++ {
			visit(list.Index(i).FieldByName("value").Elem())
		}
		entries := children.FieldByName("m").MapRange()
		for entries.Next() {
			visit(entries.Value().Elem())
		}
	}
	visit(root)
	if len(patterns) == 0 {
		t.Fatal("ServeMux inventory is empty")
	}
	return patterns
}

func sidecarInventoryServer(t *testing.T) *Server {
	t.Helper()
	_, identity, wallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{
		Wallet: wallet, IdentityPub: identity,
		MessagingPolicy: MessagingPolicy{PrivateHomes: messaging.NewPrivateHomeStore(nil, messaging.PrivateHomeOptions{})},
		CertificateGate: CertificateAdmission{Registration: http.NotFoundHandler()},
	})
	t.Cleanup(srv.Close)
	srv.SetChannels(&channels.Service{})
	(&nodewallet.NodeWallet{}).RegisterRoutes(srv.Mux(), srv.RequireAuth)
	(&v3engine.Handlers{}).Register(srv.Mux(), srv.CorsWrap)
	(&legacyshim.Shim{}).Register(srv.Mux(), srv.CorsWrap)
	return srv
}

func TestSidecarScopeRouteInventory(t *testing.T) {
	full := sidecarInventoryServer(t)
	legacy := NewServer(ServerConfig{})
	t.Cleanup(legacy.Close)
	registered := sidecarRouteInventory(t, full, legacy)
	for pattern := range registered {
		_, grant := sidecarRoutes[pattern]
		_, deny := sidecarNotGrantable[pattern]
		if grant == deny {
			t.Errorf("%q must appear in exactly one scope list", pattern)
		}
	}
	for pattern := range sidecarRoutes {
		if !registered[pattern] {
			t.Errorf("grant for unregistered route %q", pattern)
		}
	}
	for pattern := range sidecarNotGrantable {
		if !registered[pattern] {
			t.Errorf("denial for unregistered route %q", pattern)
		}
	}
}

func sidecarRouteInventory(t *testing.T, full, legacy *Server) map[string]bool {
	t.Helper()
	registered := make(map[string]bool)
	for _, mux := range []*http.ServeMux{full.mux, legacy.mux, full.brc31Mux, full.adminMux} {
		for _, pattern := range allMuxPatterns(t, mux) {
			registered[pattern] = true
		}
	}
	return registered
}

func TestSidecarGatewayDispatchInventory(t *testing.T) {
	// Host admission, TLS mesh and site dispatch never grant side-car
	// authority. The API delegate goes to the separately inventoried muxes.
	t.Run("router", func(t *testing.T) {
		require.Equal(t, []string{
			"if r.TLS != nil",
			`if (namedMesh || ipMesh) && r.URL.Path == "/mesh"`,
			"if r.ProtoMajor != 1",
			"if rt.Mesh == nil",
			"rt.Mesh.ServeHTTP(w, r)",
			"if (apiHost != \"\" && host == apiHost) || isAPIIP || isLoopbackHost(host) || isIsolated",
			"rt.API.ServeHTTP(w, r)",
			"if rt.Sites == nil",
			"rt.Sites.ServeHTTP(w, r)",
		}, sidecarGatewayBranches(t, "../gateway/router.go"))
	})
	t.Run("site", func(t *testing.T) {
		require.Equal(t, []string{
			"if !ok",
			"if !sh.limiter.Allow(key)",
			`case r.URL.Path == "/" && r.URL.Query().Has("seq")`,
			`case r.URL.Path == "/"`,
			"sh.serveSitePath(w, r, origin, NewPinnedVersions(sh.versions, origin, pin), entry)",
			`case strings.HasPrefix(r.URL.Path, "/content/")`,
			"sh.serveContentPath(w, r, origin, NewPinnedVersions(sh.versions, origin, pin), limits)",
			"default",
			"sh.serveSitePath(w, r, origin, NewPinnedVersions(sh.versions, origin, pin), entry)",
		}, sidecarGatewayBranches(t, "../gateway/site.go"))
	})
}

// These handlers dispatch directly, so there is no ServeMux tree to enumerate.
func sidecarGatewayBranches(t *testing.T, path string) []string {
	t.Helper()
	positions := token.NewFileSet()
	file, err := parser.ParseFile(positions, path, nil, 0)
	require.NoError(t, err)
	var branches []string
	for _, node := range file.Decls {
		fn, ok := node.(*ast.FuncDecl)
		if !ok || fn.Recv == nil || fn.Name.Name != "ServeHTTP" {
			continue
		}
		printNode := func(node ast.Node) string {
			var buf bytes.Buffer
			require.NoError(t, format.Node(&buf, positions, node))
			return buf.String()
		}
		ast.Inspect(fn.Body, func(node ast.Node) bool {
			switch node := node.(type) {
			case *ast.IfStmt:
				branches = append(branches, "if "+printNode(node.Cond))
				if node.Else != nil {
					branches = append(branches, "else")
				}
			case *ast.CaseClause:
				if len(node.List) == 0 {
					branches = append(branches, "default")
				}
				for _, cond := range node.List {
					branches = append(branches, "case "+printNode(cond))
				}
			case *ast.CallExpr:
				if sel, ok := node.Fun.(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "ServeHTTP", "serveSitePath", "serveContentPath":
						branches = append(branches, printNode(node))
					}
				}
			}
			return true
		})
	}
	return branches
}

func TestSidecarOrdinaryAuthGateMatrix(t *testing.T) {
	full := sidecarInventoryServer(t)
	srv := NewServer(ServerConfig{AuthToken: "operator-token"})
	t.Cleanup(srv.Close)
	control := newScopedFixture(t, srv, 0)
	caller := control.add(t, "publisher", []string{sidecar.ScopePublish}, nil)
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	for pattern := range sidecarRouteInventory(t, full, srv) {
		method, path := sampleSidecarRoute(pattern)
		for _, header := range []string{"", "X-Anvil-Auth", "Authorization"} {
			r := httptest.NewRequest(method, path, nil)
			r.RemoteAddr = "127.0.0.1:7890"
			control.sign(r, caller, nil, time.Now())
			switch header {
			case "X-Anvil-Auth":
				r.Header.Set(header, "operator-token")
			case "Authorization":
				r.Header.Set(header, "Bearer operator-token")
			}
			operator := header != ""
			if srv.isAuthed(r) != operator || srv.isOperatorToken(r) != operator || srv.operatorTokenValid(r) != operator {
				t.Errorf("%s with %q changed an ordinary caller's token decision", pattern, header)
			}
			legacy, admin := httptest.NewRecorder(), httptest.NewRecorder()
			srv.requireAuth(next)(legacy, r)
			srv.requireOperator(next).ServeHTTP(admin, r)
			if operator {
				if admin.Code != http.StatusNoContent || admin.Body.Len() != 0 {
					t.Errorf("%s with %q changed the operator response: %d %q", pattern, header, admin.Code, admin.Body)
				}
			} else if admin.Code != http.StatusUnauthorized || admin.Body.String() != "{\"error\":\"authentication required\"}\n" {
				t.Errorf("%s changed the anonymous operator response: %d %q", pattern, admin.Code, admin.Body)
			}
			if operator || method == http.MethodOptions {
				if legacy.Code != http.StatusNoContent || legacy.Body.Len() != 0 {
					t.Errorf("%s with %q changed the legacy allow response: %d %q", pattern, header, legacy.Code, legacy.Body)
				}
			} else if legacy.Code != http.StatusUnauthorized || legacy.Body.String() != "{\"error\":\"unauthorized\"}\n" {
				t.Errorf("%s changed the legacy refusal: %d %q", pattern, legacy.Code, legacy.Body)
			}
		}
	}
}

var sidecarPathParameter = regexp.MustCompile(`\{[^}]+\}`)

func sampleSidecarRoute(pattern string) (string, string) {
	method, path, specified := strings.Cut(pattern, " ")
	if !specified {
		method, path = http.MethodPost, pattern
	}
	return method, sidecarPathParameter.ReplaceAllString(strings.ReplaceAll(path, "{$}", ""), "sample")
}

// This table pins the current grant contract independently of the resolver.
var expectedSidecarGrants = map[string][]string{
	sidecar.ScopePublish: {
		"POST /data",
	},
	sidecar.ScopeOverlaySubmit: {
		"/submit",
		"POST /overlay/submit",
	},
	sidecar.ScopeBroadcast: {
		"POST /broadcast",
	},
	sidecar.ScopePrivateRead: {
		"GET /data",
		"GET /data/subscribe",
		"GET /topics",
		"GET /topics/{topic...}",
		"GET /identity/{pubkey}",
		"GET /stats",
	},
	sidecar.ScopeAdminRead: {
		"GET /admin/node",
		"GET /admin/settings",
		"GET /admin/sites",
		"GET /admin/sites/{entry}/scope",
		"GET /admin/sites/{entry}/dns",
		"GET /admin/peers",
		"GET /admin/upgrade",
		"GET /admin/doctor",
		"GET /admin/topics",
		"GET /admin/topic-rules",
		"GET /admin/tx/{txid}",
		"GET /admin/tx",
		"GET /admin/storage",
		"GET /admin/storage/files",
		"GET /admin/ohttp",
		"GET /admin/storage/blocklist",
		"GET /admin/channels",
		"GET /admin/channels/{id}",
	},
	sidecar.ScopeAdminWrite: {
		"POST /admin/sites",
		"DELETE /admin/sites/{entry}",
		"PUT /admin/sites/{entry}/pin",
		"DELETE /admin/sites/{entry}/pin",
		"PUT /admin/sites/{entry}/scope-limits",
		"DELETE /admin/sites/{entry}/scope-limits",
		"POST /admin/peers",
		"DELETE /admin/peers",
		"DELETE /admin/peers/{identity}",
		"PUT /admin/topics/{manager}",
		"DELETE /admin/topics/{manager}",
		"PUT /admin/topic-rules",
		"DELETE /admin/topic-rules",
		"PUT /admin/tx/{txid}",
		"POST /admin/tx",
	},
	sidecar.ScopeWatch: {
		"POST /mempool/watch",
		"DELETE /mempool/watch",
	},
}

func TestSidecarScopeRouteMatrix(t *testing.T) {
	srv := sidecarInventoryServer(t)
	template := srv.mux
	stub := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if scopedCallScope(r) == "" {
			t.Error("missing control-listener marker")
		}
		w.WriteHeader(http.StatusNoContent)
	})
	srv.mux = http.NewServeMux()
	for _, pattern := range allMuxPatterns(t, template) {
		if pattern == "/admin" || pattern == "/admin/" {
			srv.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { srv.adminMux.ServeHTTP(w, r) })
		} else {
			srv.mux.Handle(pattern, stub)
		}
	}
	admin := http.NewServeMux()
	for _, pattern := range allMuxPatterns(t, srv.adminMux) {
		admin.Handle(pattern, stub)
	}
	srv.adminMux = admin
	control := newScopedFixture(t, srv, 0)
	keys := []string{sidecar.ScopePublish, sidecar.ScopeOverlaySubmit, sidecar.ScopeBroadcast,
		sidecar.ScopePrivateRead, sidecar.ScopeAdminRead, sidecar.ScopeAdminWrite, sidecar.ScopeWatch}
	callers := make(map[string]scopedCaller)
	for i, scope := range keys {
		callers[scope] = control.add(t, "scope-"+string(rune('a'+i)), []string{scope}, nil)
	}
	expected := make(map[string]string)
	for scope, patterns := range expectedSidecarGrants {
		for _, pattern := range patterns {
			require.NotContains(t, expected, pattern)
			expected[pattern] = scope
		}
	}
	require.Len(t, sidecarRoutes, len(expected))
	for pattern, grant := range expected {
		require.Equal(t, grant, sidecarRoutes[pattern].scope, pattern)
		method, path := sampleSidecarRoute(pattern)
		for _, scope := range keys {
			want := http.StatusUnauthorized
			if scope == grant {
				want = http.StatusNoContent
			}
			if got := control.call(t, callers[scope], method, path, nil).status; got != want {
				t.Errorf("scope %s on %s: %d, want %d", scope, pattern, got, want)
			}
		}
	}
	all := control.add(t, "all-scopes", keys, nil)
	for pattern := range sidecarNotGrantable {
		method, path := sampleSidecarRoute(pattern)
		// The bare admin mount has no route at its root.
		if got := control.call(t, all, method, path, nil).status; got != http.StatusUnauthorized {
			t.Errorf("all scopes on %s: %d, want 401", pattern, got)
		}
	}
	for _, pattern := range []string{"HEAD /admin/node", "HEAD /data", "GET /submit", "PUT /submit", "POST /unknown",
		"POST /admin/identity/export", "POST /admin/identity/import", "POST /admin/sidecars", "DELETE /admin/sidecars/sample"} {
		method, path := sampleSidecarRoute(pattern)
		if got := control.call(t, all, method, path, nil).status; got != http.StatusUnauthorized {
			t.Errorf("all scopes on %s: %d, want 401", pattern, got)
		}
	}
	// Public route resolution remains unmarked.
	if scope := scopedCallScope(httptest.NewRequest(http.MethodPost, "/data", nil)); scope != "" {
		t.Fatalf("unmarked request has scope %q", scope)
	}
}
