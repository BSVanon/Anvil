package gateway

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/crypto/acme/autocert"
)

func TestRouterAPIIPHosts(t *testing.T) {
	rt := &Router{
		API:    http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		APIIPs: NewAPIIPSet([]string{"89.144.47.58", "2a0f:85c1:b73:5dd::a"}),
	}
	for _, tt := range []struct {
		host string
		want int
	}{
		{"89.144.47.58", 204}, {"89.144.47.58:443", 204},
		{"2a0f:85c1:b73:5dd::a", 204}, {"[2a0f:85c1:b73:5dd::a]", 204},
		{"[2A0F:85C1:0B73:05DD:0:0:0:A]:443", 204},
		{"89.144.47.59", 404}, {"[2a0f:85c1:b73:5dd::b]:443", 404},
		{"[::ffff:89.144.47.58]:443", 404},
	} {
		t.Run(tt.host, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/status", nil)
			r.Host = tt.host
			w := httptest.NewRecorder()
			rt.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d", w.Code, tt.want)
			}
		})
	}
}

func TestRouterTLSIPMesh(t *testing.T) {
	router := &Router{
		API:     http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }),
		Mesh:    http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusSwitchingProtocols) }),
		APIHost: "api.example",
		APIIPs:  NewAPIIPSet([]string{"89.144.47.58", "2a0f:85c1:b73:5dd::a"}),
	}
	for _, tt := range []struct {
		name, host, sni string
		tls             bool
		want            int
	}{
		{"v4 no SNI", "89.144.47.58", "", true, 101},
		{"v6 no SNI", "[2a0f:85c1:b73:5dd::a]:443", "", true, 101},
		{"plaintext IP", "89.144.47.58", "", false, 204},
		{"IP with api_host SNI", "89.144.47.58", "api.example", true, 204},
		{"IP with other SNI", "89.144.47.58", "site.example", true, 204},
		{"IP with dot SNI", "89.144.47.58", ".", true, 204},
		{"unlisted IP", "89.144.47.59", "", true, 404},
		{"name with matching SNI", "API.example", "api.example.", true, 101},
		{"name with other SNI", "api.example", "site.example", true, 204},
		{"name with empty SNI", "api.example", "", true, 204},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/mesh", nil)
			r.Host = tt.host
			if tt.tls {
				r.TLS = &tls.ConnectionState{ServerName: tt.sni}
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			if w.Code != tt.want {
				t.Fatalf("status = %d, want %d", w.Code, tt.want)
			}
		})
	}
}

func TestHTTPRedirectAPIIPs(t *testing.T) {
	server := NewHTTPServerWithAPIIPs(":0", &autocert.Manager{}, nil, "api.example",
		NewAPIIPSet([]string{"89.144.47.58", "2a0f:85c1:b73:5dd::a"}))
	for _, tt := range []struct{ host, authority string }{
		{"89.144.47.58:80", "89.144.47.58"},
		{"[2a0f:85c1:b73:5dd::a]:80", "[2a0f:85c1:b73:5dd::a]"},
		{"[2a0f:85c1:b73:5dd::a]", "[2a0f:85c1:b73:5dd::a]"},
		{"2a0f:85c1:b73:5dd::a", "[2a0f:85c1:b73:5dd::a]"},
		{"API.example:80", "API.example"},
		{"[2a0f:85c1:b73:5dd::b]:80", ""},
		{"other.example", ""},
	} {
		t.Run(tt.host, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/path?a=b", nil)
			r.Host = tt.host
			w := httptest.NewRecorder()
			server.Handler.ServeHTTP(w, r)
			if tt.authority == "" {
				if w.Code != http.StatusNotFound {
					t.Fatalf("status = %d, want 404", w.Code)
				}
				return
			}
			if w.Code != http.StatusPermanentRedirect || w.Header().Get("Location") != "https://"+tt.authority+"/path?a=b" {
				t.Fatalf("status = %d, location = %q", w.Code, w.Header().Get("Location"))
			}
		})
	}
	if got := stripHostPort("[2a0f:85c1:b73:5dd::a]:80"); got != "[2a0f:85c1:b73:5dd::a]" {
		t.Fatalf("stripHostPort = %q", got)
	}
}
