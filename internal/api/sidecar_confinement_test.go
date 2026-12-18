package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func TestSidecarPathConfinement(t *testing.T) {
	received := make(chan *http.Request, 32)
	handler, secrets, upstream, forwarded := sidecarFixture(t, func(w http.ResponseWriter, r *http.Request) {
		received <- r
		w.WriteHeader(http.StatusNoContent)
	}, func(e *sidecar.Entry) { e.BasePath = "/base/" })
	for _, tc := range []struct {
		target, wire string
	}{
		{"/svc/x/./a", ""},
		{"/svc/x/../a", ""},
		{"/svc/x/a/.", ""},
		{"/svc/x/a/..", ""},
		{"/svc/x/%2E/a", ""},
		{"/svc/x/%2e%2E/a", ""},
		{"/svc/x/a/.%2e", ""},
		{"/svc/x/%252e%252e/child", ""},
		{"/svc/x/%252E%252e", ""},
		{"/svc/x/..;x/child", ""},
		{"/svc/x/.;/child", ""},
		{"/svc/x/%2e%2e;x", ""},
		{"/svc/x/...;/child", ""},
		{"/svc/x/%2e%3b%2e/child", ""},
		{"/svc/x/a%2fb", ""},
		{"/svc/x/a%2Fb", ""},
		{"/svc/x/a%5cb", ""},
		{"/svc/x/a%5Cb", ""},
		{"/svc/x/a\\b", ""},
		{"/svc/x/a%00b", ""},
		{"/svc/x/a%0Ab", ""},
		{"/svc/x/a%7Fb", ""},
		{"/svc/x/a%C2%85b", ""},
		{"/svc/x", "/base/"},
		{"/svc/x/", "/base/"},
		{"/svc/x//a///b/", "/base//a///b/"},
		{"/svc/x/a%20b", "/base/a%20b"},
		{"/svc/x/a;b/child", "/base/a;b/child"},
		{"/svc/x/a?", "/base/a"},
		{"/svc/x?", "/base/"},
	} {
		t.Run(tc.target, func(t *testing.T) {
			before := forwarded.Load()
			req := httptest.NewRequest("GET", tc.target, nil)
			if tc.wire == "" {
				req.Body = io.NopCloser(unreadSidecarBody{t})
				req.ContentLength = 1
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if tc.wire == "" {
				assertSidecarError(t, w, 400, "ERR_SIDECAR_BAD_PATH", upstream.URL)
				require.Equal(t, before, forwarded.Load())
				return
			}
			require.Equal(t, http.StatusNoContent, w.Code)
			require.Equal(t, before+1, forwarded.Load())
			got := <-received
			require.Equal(t, tc.wire, got.RequestURI)
			assertSidecarSignature(t, secrets, got, "")
		})
	}
}

type unreadSidecarBody struct{ t *testing.T }

func (b unreadSidecarBody) Read([]byte) (int, error) {
	b.t.Error("bad sidecar path reached the request body")
	return 0, io.EOF
}

func TestSidecarCORSPreflightForEveryConfiguredMethod(t *testing.T) {
	handler, _, _, forwarded := sidecarFixture(t, func(http.ResponseWriter, *http.Request) {
		t.Error("preflight reached the upstream")
	}, func(e *sidecar.Entry) { e.Methods = []string{"DELETE", "PATCH", "PUT", "POST", "GET"} })
	for _, method := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest("OPTIONS", "/svc/x", nil)
			req.Header.Set("Origin", "https://example.test")
			req.Header.Set("Access-Control-Request-Method", method)
			req.Header.Set("Access-Control-Request-Headers", "Content-Type")
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			require.Equal(t, http.StatusNoContent, w.Code)
			require.Equal(t, "*", w.Header().Get("Access-Control-Allow-Origin"))
			require.Equal(t, "GET, POST, PUT, PATCH, DELETE, OPTIONS", w.Header().Get("Access-Control-Allow-Methods"))
			require.Equal(t, corsAllowedHeaders, w.Header().Get("Access-Control-Allow-Headers"))
			require.Equal(t, corsExposedHeaders, w.Header().Get("Access-Control-Expose-Headers"))
		})
	}
	require.Zero(t, forwarded.Load())
}
