package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/BSVanon/Anvil/internal/content"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func addSidecarHeaderEntry(t *testing.T, srv *Server, dir, upstream string, request, response []string) *sidecar.Registry {
	t.Helper()
	registry := sidecar.New(dir, nil)
	srv.SetSidecars(registry)
	fields := map[string]any{"name": "x", "auth": "none", "upstream": upstream}
	if request != nil {
		fields["request_headers"] = request
	}
	if response != nil {
		fields["response_headers"] = response
	}
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	var entry sidecar.Entry
	require.NoError(t, json.Unmarshal(raw, &entry))
	require.NoError(t, registry.Add(entry))
	return registry
}

func TestSidecarRangeAndConnectionHeaders(t *testing.T) {
	stub := newSidecarStub(t, func(w http.ResponseWriter, call sidecarCall) {
		w.Header().Add("Connection", "X-Hidden, Keep-Alive")
		w.Header().Add("Connection", "x-also-hidden")
		w.Header().Set("X-Hidden", "upstream")
		w.Header().Set("X-Also-Hidden", "upstream")
		w.Header().Set("Cache-Control", "max-age=60")
		w.Header().Add("X-Visible", "first")
		w.Header().Add("X-Visible", "second")
		if call.header.Get("Range") == "bytes=2-3" {
			w.Header().Set("Content-Range", "bytes 2-3/5")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("cd"))
			return
		}
		_, _ = w.Write([]byte("abcde"))
	})
	srv := testServer(t)
	registry := addSidecarHeaderEntry(t, srv, t.TempDir(), stub.server.URL,
		[]string{"range", "X-Hidden", "x-also-hidden", "x-visible", "accept"},
		[]string{"content-range", "X-Hidden", "x-also-hidden", "x-visible", "cache-control"})
	startSidecarRegistry(t, registry)
	req := httptest.NewRequest(http.MethodGet, "/svc/x/file", nil)
	req.Header.Set("Range", "bytes=2-3")
	req.Header.Set("Accept", "text/plain")
	req.Header.Set("X-Hidden", "client")
	req.Header.Set("X-Also-Hidden", "client")
	req.Header.Add("X-Visible", "one")
	req.Header.Add("X-Visible", "two")
	req.Header.Add("Connection", "x-hidden, Keep-Alive")
	req.Header.Add("Connection", "X-Also-Hidden")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)
	require.Equal(t, http.StatusPartialContent, w.Code)
	require.Equal(t, "cd", w.Body.String())
	require.Equal(t, "bytes 2-3/5", w.Header().Get("Content-Range"))
	require.Equal(t, []string{"first", "second"}, w.Header().Values("X-Visible"))
	require.Equal(t, []string{"max-age=60"}, w.Header().Values("Cache-Control"))
	calls := stub.recorded()
	require.Len(t, calls, 1)
	require.Equal(t, []string{"one", "two"}, calls[0].header.Values("X-Visible"))
	require.Equal(t, []string{"text/plain"}, calls[0].header.Values("Accept"))
	for _, key := range []string{"Connection", "X-Hidden", "X-Also-Hidden"} {
		require.Empty(t, calls[0].header.Values(key), key)
		require.Empty(t, w.Header().Values(key), key)
	}
}

func TestSidecarLocationHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, target, publicURL string
		locations               []string
		status                  int
		pass                    bool
	}{
		{"redirect relative", "http://node.example", "", []string{"next?updated=1#item"}, 302, true},
		{"created root-relative", "http://node.example", "", []string{"/svc/x/item"}, 201, true},
		{"TLS offload rejects backend scheme", "http://node.example", "https://node.example", []string{"http://node.example/svc/x/item"}, 302, false},
		{"TLS offload accepts public scheme", "http://node.example", "https://node.example", []string{"https://NODE.EXAMPLE:443/svc/x/item"}, 201, true},
		{"proxy Host rewrite rejects backend origin", "http://proxy.example:8080", "https://node.example", []string{"http://proxy.example:8080/svc/x/item"}, 302, false},
		{"proxy Host rewrite accepts public origin", "http://proxy.example:8080", "https://node.example:8443", []string{"https://node.example:8443/svc/x/item"}, 302, true},
		{"no public URL rejects absolute", "https://node.example", "", []string{"https://node.example/svc/x/item"}, 302, false},
		{"cross-origin host", "https://node.example", "https://node.example", []string{"https://other.example/svc/x/item"}, 302, false},
		{"cross-origin port", "https://node.example", "https://node.example", []string{"https://node.example:8443/svc/x/item"}, 201, false},
		{"scheme-relative authority", "https://node.example", "https://node.example", []string{"//node.example/svc/x/item"}, 302, false},
		{"absolute out-of-prefix", "https://node.example", "https://node.example", []string{"https://node.example/svc/x-other/item"}, 201, false},
		{"out-of-prefix", "http://node.example", "", []string{"/svc/x-other/item"}, 201, false},
		{"relative escape", "http://node.example", "", []string{"../other/item"}, 302, false},
		{"encoded segments", "http://node.example", "", []string{"/svc/x/%2e%2e/other/item"}, 302, false},
		{"duplicate location", "http://node.example", "", []string{"/svc/x/one", "/svc/x/two"}, 302, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := newSidecarStub(t, func(w http.ResponseWriter, _ sidecarCall) {
				for _, location := range tc.locations {
					w.Header().Add("Location", location)
				}
				w.WriteHeader(tc.status)
			})
			srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.PublicURL = tc.publicURL })
			reg := addSidecarHeaderEntry(t, srv, t.TempDir(), stub.server.URL, nil, []string{"location"})
			startSidecarRegistry(t, reg)
			w := httptest.NewRecorder()
			srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.target+"/svc/x/current", nil))
			require.Equal(t, tc.status, w.Code)
			if tc.pass {
				require.Equal(t, tc.locations, w.Header().Values("Location"))
			} else {
				require.Empty(t, w.Header().Values("Location"))
			}
		})
	}
}

func TestSidecarAdminHeaderRefusals(t *testing.T) {
	srv := testServer(t)
	dir := t.TempDir()
	addSidecarHeaderEntry(t, srv, dir, "http://127.0.0.1:1", nil, nil)
	state := filepath.Join(dir, "sidecar-state.json")
	before, err := os.ReadFile(state)
	require.NoError(t, err)
	check := func(t *testing.T, names []string) {
		t.Helper()
		for _, field := range []string{"request_headers", "response_headers"} {
			t.Run(field, func(t *testing.T) {
				fields := map[string]any{"name": "x", "upstream": "http://127.0.0.1:1", field: names}
				raw, err := json.Marshal(fields)
				require.NoError(t, err)
				w := tokenAdminRequest(srv, http.MethodPut, "/admin/sidecars/x", "test-token", string(raw))
				require.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
				require.Equal(t, "ERR_SIDECAR_INVALID_HEADERS", codeOf(t, w))
				require.Contains(t, w.Body.String(), `"error":"Invalid sidecar header list."`)
				after, err := os.ReadFile(state)
				require.NoError(t, err)
				require.Equal(t, before, after)
			})
		}
	}
	t.Run("never forward", func(t *testing.T) {
		for _, name := range []string{
			"Authorization", "cOoKiE", "Set-Cookie", "Proxy-Authorization", "pRoXy-Custom",
			"X-BsV-Custom", "x-bsv-payment", "x-bsv-payment-version", "x-bsv-payment-satoshis-required",
			"x-bsv-payment-derivation-prefix", "x-bsv-auth-identity-key", "x-bsv-payment-known-txids", "x-bsv-payment-satoshis-paid",
			"Connection", "Keep-Alive", "TE", "Trailer", "Transfer-Encoding", "Upgrade", "HTTP2-Settings",
			"Host", "Content-Length", "X-Anvil-Auth", "X-Anvil-Sidecar-Signature", "X-App-Token", "X402-Receipt", "Access-Control-Allow-Origin",
		} {
			t.Run(name, func(t *testing.T) { check(t, []string{name}) })
		}
	})
	t.Run("invalid name", func(t *testing.T) { check(t, []string{"bad name"}) })
	t.Run("duplicate name", func(t *testing.T) { check(t, []string{"X-Example", "x-example"}) })
	t.Run("too many names", func(t *testing.T) {
		names := make([]string, 17)
		for i := range names {
			names[i] = fmt.Sprintf("X-Test-%d", i)
		}
		check(t, names)
	})
	t.Run("too many name bytes", func(t *testing.T) { check(t, []string{strings.Repeat("a", 512), strings.Repeat("b", 513)}) })
	for _, name := range []string{"x402-CHALLENGE", "rEfReSh"} {
		t.Run(name, func(t *testing.T) { check(t, []string{name}) })
	}
}

func TestSidecarResponseHeaderBudget(t *testing.T) {
	stub := newSidecarStub(t, func(w http.ResponseWriter, call sidecarCall) {
		w.Header().Set("X-Visible", "should not leak from a rejected response")
		switch call.path {
		case "/bytes":
			w.Header().Set("X-Big", strings.Repeat("a", 8192))
		case "/count":
			for range 33 {
				w.Header().Add("X-Big", "line")
			}
		}
		_, _ = w.Write([]byte("upstream body"))
	})
	srv := testServer(t)
	reg := addSidecarHeaderEntry(t, srv, t.TempDir(), stub.server.URL, nil, []string{"X-Big", "X-Visible"})
	startSidecarRegistry(t, reg)
	for _, path := range []string{"/bytes", "/count"} {
		for _, scoped := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s scoped=%t", path, scoped), func(t *testing.T) {
				want := http.StatusBadGateway
				srv.ContentServer().SetServePolicy(content.ServeAll, nil)
				if scoped {
					srv.ContentServer().SetServePolicy(content.ServeScoped, adminTxScope{})
					want = http.StatusNotFound
				}
				w := httptest.NewRecorder()
				srv.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/svc/x"+path, nil))
				require.Equal(t, want, w.Code, w.Body.String())
				require.Empty(t, w.Header().Get("X-Big"))
				require.Empty(t, w.Header().Get("X-Visible"))
				require.NotContains(t, w.Body.String(), "upstream body")
			})
		}
	}
}

func TestScopedSidecarUpstreamFailuresAreNeutral(t *testing.T) {
	stub := newSidecarStub(t, func(w http.ResponseWriter, call sidecarCall) {
		if call.path == "/long" {
			_, _ = w.Write([]byte(strings.Repeat("a", 1024)))
			return
		}
		w.Header().Set("Content-Type", "application/private")
		w.Header().Set("Cache-Control", "max-age=60")
		status := map[string]int{"/payment": 402, "/internal": 500, "/missing": 404}[call.path]
		w.WriteHeader(status)
		_, _ = w.Write([]byte("upstream detail"))
	})
	srv := testServer(t)
	srv.ContentServer().SetServePolicy(content.ServeScoped, adminTxScope{})
	reg, _ := runSidecarRegistry(t, stub.server.URL, func(e *sidecar.Entry) { e.Auth, e.MaxResponseBytes = "none", 128 })
	srv.SetSidecars(reg)
	check := func(t *testing.T, path string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/svc/x"+path, nil)
		w, neutral := httptest.NewRecorder(), httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		http.NotFound(neutral, req)
		require.Equal(t, neutral.Code, w.Code, w.Body.String())
		require.Equal(t, neutral.Body.String(), w.Body.String())
		require.Equal(t, neutral.Header().Get("Content-Type"), w.Header().Get("Content-Type"))
		require.Empty(t, w.Header().Get("Cache-Control"))
	}
	for _, path := range []string{"/payment", "/internal", "/missing", "/long"} {
		t.Run(path, func(t *testing.T) { check(t, path) })
	}
	t.Run("client body read", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/svc/x/internal", iotest.ErrReader(errors.New("client read error")))
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, req)
		require.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
	})
	stub.server.Close()
	t.Run("upstream disconnected", func(t *testing.T) { check(t, "/internal") })
}

func TestSidecarAdditionalRequestHeadersArePaymentBound(t *testing.T) {
	var entry sidecar.Entry
	require.NoError(t, json.Unmarshal([]byte(`{"name":"x","upstream":"http://127.0.0.1:1","request_headers":["Range"]}`), &entry))
	req := httptest.NewRequest(http.MethodGet, "/svc/x/file", nil)
	baseline := bindSidecarRequest(req, entry, "unknown", [32]byte{}).binding
	req.Header.Set("Range", "bytes=0-4")
	first := bindSidecarRequest(req, entry, "unknown", [32]byte{}).binding
	req.Header.Set("Range", "bytes=5-9")
	second := bindSidecarRequest(req, entry, "unknown", [32]byte{}).binding
	require.NotEqual(t, baseline, first)
	require.NotEqual(t, first, second)
	req.Header.Set("Connection", "range")
	require.Equal(t, baseline, bindSidecarRequest(req, entry, "unknown", [32]byte{}).binding)
}
