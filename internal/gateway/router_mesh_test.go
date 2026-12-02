package gateway

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/net/websocket"
)

func TestRouterMeshIsExactAndAPIHostOnly(t *testing.T) {
	mesh := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("MESH"))
	})
	sites := newTestSiteHandler(t, "site.example.org", testOutpoint(33, 0))
	router := &Router{API: stubAPIHandler(), Mesh: mesh, Sites: sites, APIHost: "api.example.org"}

	tests := []struct {
		name string
		host string
		sni  string
		path string
		code int
		want string
	}{
		{name: "api host exact path", host: "api.example.org", sni: "api.example.org", path: "/mesh", code: http.StatusOK, want: "MESH"},
		{name: "normalized api host and SNI", host: "API.EXAMPLE.ORG.:443", sni: "API.EXAMPLE.ORG.:443", path: "/mesh", code: http.StatusOK, want: "MESH"},
		{name: "site SNI cannot spoof API Host", host: "api.example.org", sni: "site.example.org", path: "/mesh", code: http.StatusOK, want: "API"},
		{name: "empty SNI cannot reach mesh", host: "api.example.org", path: "/mesh", code: http.StatusOK, want: "API"},
		{name: "api host child path", host: "api.example.org", sni: "api.example.org", path: "/mesh/", code: http.StatusOK, want: "API"},
		{name: "site host", host: "site.example.org", sni: "site.example.org", path: "/mesh", code: http.StatusNotFound, want: "404 page not found\n"},
		{name: "loopback keeps API behavior", host: "localhost", sni: "localhost", path: "/mesh", code: http.StatusOK, want: "API"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "https://"+test.host+test.path, nil)
			req.Host = test.host
			req.TLS = &tls.ConnectionState{ServerName: test.sni}
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, req)
			if recorder.Code != test.code || recorder.Body.String() != test.want {
				t.Fatalf("status/body = %d %q, want %d %q", recorder.Code, recorder.Body.String(), test.code, test.want)
			}
		})
	}
	if got := sites.Stats()["gateway_requests"]; got != 1 {
		t.Fatalf("site handler saw %d requests, want one for the site host's /mesh path", got)
	}
}

func TestRouterMeshRefusesHTTP2BeforeWebSocketHandler(t *testing.T) {
	mesh := websocket.Handler(func(*websocket.Conn) {})
	router := &Router{API: stubAPIHandler(), Mesh: mesh, APIHost: "api.example.org"}
	req := httptest.NewRequest(http.MethodGet, "https://api.example.org/mesh", nil)
	req.Host = "api.example.org"
	req.TLS = &tls.ConnectionState{ServerName: "api.example.org"}
	req.Proto = "HTTP/2.0"
	req.ProtoMajor = 2
	req.ProtoMinor = 0
	recorder := httptest.NewRecorder()

	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusHTTPVersionNotSupported {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusHTTPVersionNotSupported)
	}
}

func TestRouterMeshFailsClosedWithoutHandler(t *testing.T) {
	router := &Router{API: stubAPIHandler(), APIHost: "api.example.org"}
	req := httptest.NewRequest(http.MethodGet, "https://api.example.org/mesh", nil)
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, req)
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 when the mesh manager is unavailable", recorder.Code)
	}
}
