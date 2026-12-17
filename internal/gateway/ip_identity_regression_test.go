package gateway

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/crypto/acme/autocert"
)

func TestHTTPRedirectUsesValidatedAuthority(t *testing.T) {
	server := NewHTTPServerWithAPIIPs(":0", &autocert.Manager{}, nil, "api.example",
		NewAPIIPSet([]string{"198.51.100.10"}))
	for _, host := range []string{"198.51.100.10", "api.example"} {
		for _, tt := range []struct {
			name, target, suffix string
			status               int
		}{
			{"origin", "/some%2Fpath?a=b", "/some%2Fpath?a=b", http.StatusPermanentRedirect},
			{"absolute", "http://other.example/another%2Fpath?x=y", "/another%2Fpath?x=y", http.StatusPermanentRedirect},
			{"empty query", "/path?", "/path?", http.StatusPermanentRedirect},
			{"opaque", "foo:opaque", "", http.StatusBadRequest},
			{"asterisk", "*", "", http.StatusBadRequest},
		} {
			t.Run(host+"/"+tt.name, func(t *testing.T) {
				r := httptest.NewRequest(http.MethodGet, tt.target, nil)
				r.Host = host
				w := httptest.NewRecorder()
				server.Handler.ServeHTTP(w, r)
				wantLocation := ""
				if tt.status == http.StatusPermanentRedirect {
					wantLocation = "https://" + host + tt.suffix
				}
				if got := w.Header().Get("Location"); w.Code != tt.status || got != wantLocation {
					t.Fatalf("status = %d, Location = %q, want %d and %q", w.Code, got, tt.status, wantLocation)
				}
			})
		}
	}
}

func TestRouterAPIIPMeshRejectsNamedAdmission(t *testing.T) {
	const ip = "198.51.100.10"
	router := &Router{
		API:     http.NotFoundHandler(),
		Mesh:    http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusSwitchingProtocols) }),
		APIHost: ip,
		APIIPs:  NewAPIIPSet([]string{ip}),
	}
	r := httptest.NewRequest(http.MethodGet, "https://"+ip+"/mesh", nil)
	r.TLS = &tls.ConnectionState{ServerName: ip}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, r)
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 from the API fallback", w.Code)
	}
}
