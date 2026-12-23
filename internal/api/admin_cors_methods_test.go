package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Every admin method must pass a browser preflight, with and without a node
// wallet, so a browser client can reach each route it is allowed to call.
func TestAdminPreflightAllowsEveryAdminMethod(t *testing.T) {
	_, _, wallet := newKeyWallet(t)
	servers := map[string]*Server{
		"brc31":      NewServer(ServerConfig{Wallet: wallet}),
		"token-only": NewServer(ServerConfig{AuthToken: "token"}),
	}
	t.Cleanup(servers["brc31"].Close)
	txPath := "/admin/tx/" + strings.Repeat("0", 64)
	cases := []struct{ method, path string }{
		{http.MethodGet, "/admin/node"},
		{http.MethodGet, "/admin/adverts"},
		{http.MethodPost, "/admin/adverts/revoke"},
		{http.MethodGet, "/admin/sidecars"},
		{http.MethodPost, "/admin/sidecars"},
		{http.MethodPut, "/admin/sidecars/worker"},
		{http.MethodDelete, "/admin/sidecars/worker"},
		{http.MethodPatch, "/admin/settings"},
		{http.MethodPatch, "/admin/upgrade"},
		{http.MethodPost, "/admin/restart"},
		{http.MethodDelete, "/admin/peers"},
		{http.MethodPut, txPath},
		{http.MethodPost, "/admin/tx"},
		{http.MethodPost, "/admin/alerts/test"},
		{http.MethodGet, "/admin/push"},
		{http.MethodPost, "/admin/push/remove"},
		{http.MethodGet, "/admin/ohttp"},
		{http.MethodPost, "/admin/ohttp/rotate"},
		{http.MethodPut, "/admin/sites/site.example/pin"},
		{http.MethodDelete, "/admin/sites/site.example/pin"},
		{http.MethodGet, "/admin/sites/site.example/scope"},
		{http.MethodGet, "/admin/sites/site.example/dns"},
		{http.MethodPut, "/admin/sites/site.example/scope-limits"},
		{http.MethodDelete, "/admin/sites/site.example/scope-limits"},
	}
	for name, srv := range servers {
		for _, tc := range cases {
			t.Run(name+" "+tc.method+" "+tc.path, func(t *testing.T) {
				if strings.HasPrefix(tc.path, "/admin/adverts") {
					actual := httptest.NewRequest(tc.method, tc.path, nil)
					want := tc.method + " " + tc.path
					if _, pattern := srv.adminMux.Handler(actual); pattern != want {
						t.Fatalf("admin route pattern = %q, want %q", pattern, want)
					}
					if name == "brc31" {
						if _, pattern := srv.brc31Mux.Handler(actual); pattern != want {
							t.Fatalf("signed admin route pattern = %q, want %q", pattern, want)
						}
					}
				}
				request := httptest.NewRequest(http.MethodOptions, tc.path, nil)
				request.Header.Set("Origin", "https://client.invalid")
				request.Header.Set("Access-Control-Request-Method", tc.method)
				recorder := httptest.NewRecorder()
				srv.Handler().ServeHTTP(recorder, request)
				if recorder.Code != http.StatusNoContent {
					t.Fatalf("preflight status = %d, want 204", recorder.Code)
				}
				if !headerHasToken(recorder.Header().Get("Access-Control-Allow-Methods"), tc.method) {
					t.Fatalf("Access-Control-Allow-Methods %q does not contain %q", recorder.Header().Get("Access-Control-Allow-Methods"), tc.method)
				}
			})
		}
	}
}
