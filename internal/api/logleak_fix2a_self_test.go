package api

import (
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/testlog"
	"github.com/stretchr/testify/require"
)

func TestLogLeakG2cSignedAuditFramingHeaders(t *testing.T) {
	s := testlog.For(t.Name())
	const path = "/member/requestSyncResponse"
	var failures []string
	headers := &logLeakSignedHeaders{path: path, t: t, sentinels: &s,
		fail: func(format string, args ...any) { failures = append(failures, fmt.Sprintf(format, args...)) }}
	reached := false
	transport := headers.wrap(testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
		reached = true
		for _, name := range logLeakAuthResponseHeaders {
			require.Equal(t, "fixture-framing", r.Header.Get(name))
		}
		return httptest.NewRecorder().Result(), nil
	}))
	request := func() *http.Request {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, path, nil)
		for _, name := range logLeakAuthResponseHeaders {
			r.Header.Set(name, "fixture-framing")
		}
		return r
	}

	r := request()
	r.Header.Set("X-Bsv-Auth-Probe", "unregistered-fixture-header")
	_, err := transport.RoundTrip(r)
	require.ErrorContains(t, err, "untracked header x-bsv-auth-probe")
	require.Len(t, failures, 1, "the rejected audit is recorded on the test")
	require.Contains(t, failures[0], "untracked header x-bsv-auth-probe")
	require.False(t, reached)

	resp, err := transport.RoundTrip(request())
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.True(t, reached)
}

func TestLogLeakG2cBinaryRequestAudit(t *testing.T) {
	s := testlog.For(t.Name())
	body := "\x00\xffunregistered binary fixture"
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/submit", strings.NewReader(body))
	setLogLeakHeaders(req, s)
	req.Header.Set("Content-Type", "application/octet-stream")

	require.ErrorContains(t, validateLogLeakRequest(req, s), "untracked binary body raw")
	s.RegisterExact("binary request body", body)
	require.ErrorContains(t, validateLogLeakRequest(req, s), "untracked binary body hex")

	hexBody := hex.EncodeToString([]byte(body))
	for _, token := range []string{hexBody, strings.ToUpper(hexBody), base64.StdEncoding.EncodeToString([]byte(body)),
		base64.RawStdEncoding.EncodeToString([]byte(body)), base64.URLEncoding.EncodeToString([]byte(body)),
		base64.RawURLEncoding.EncodeToString([]byte(body))} {
		s.RegisterExact("binary request body", token)
	}
	require.NoError(t, validateLogLeakRequest(req, s))
	retained, err := io.ReadAll(req.Body)
	require.NoError(t, err)
	require.Equal(t, body, string(retained))
	for _, dump := range []string{body, hexBody, base64.StdEncoding.EncodeToString([]byte(body))} {
		require.Contains(t, s.Find("log", "body="+dump), testlog.Finding{Surface: "log", Kind: "binary request body"})
	}
}

func TestLogLeakG2cOuterHandshakeAndConfigHeaders(t *testing.T) {
	for _, exchange := range []struct {
		name, method string
	}{
		{"auth handshake", http.MethodPost},
		{"key configuration", http.MethodGet},
	} {
		logLeakFailingFixture(t, exchange.name, "header X-Outer-Probe exposes query", func(t *testing.T) {
			s := testlog.For(t.Name())
			srv := testServer(t)
			defer srv.Close()
			mux := srv.Handler()
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == ohttpGatewayPath && r.Method == exchange.method {
					w.Header().Set("X-Outer-Probe", s.Query)
				}
				mux.ServeHTTP(w, r)
			})
			headers := &logLeakSignedHeaders{path: "/relay/q", t: t, sentinels: &s}
			transport := headers.wrap(testlog.TransportFunc(func(r *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				logLeakOHTTP(t, srv, handler, r, w)
				return w.Result(), nil
			}))
			body := `{"initialNonce":"fixture-client-nonce","identityKey":"fixture-client-identity"}`
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, logLeakAuthPath, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := transport.RoundTrip(req)
			require.NoError(t, err)
			require.NoError(t, resp.Body.Close())
		})
	}
}
