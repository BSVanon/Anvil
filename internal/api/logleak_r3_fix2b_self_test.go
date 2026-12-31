package api

import (
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/auth/brc104"
	"github.com/stretchr/testify/require"
)

func TestLogLeakG2cSignedSetupNonce(t *testing.T) {
	for _, test := range []struct {
		name, row, logSurface string
	}{
		{"sidecar direct", "GET /svc/", "log"},
		{"sidecar OHTTP", "POST /svc/", "log"},
		{"member GASP", "POST /member/requestSyncResponse", "log (Anvil reply)"},
		{"messaging", "POST /sendMessage", "log"},
	} {
		t.Run(test.name, func(t *testing.T) {
			expectLogLeakProbeFailure(t, test.logSurface+" exposes handshake client nonce", func() {
				row := logLeakRoutes[test.row]
				require.NotNil(t, row.probe)
				checks := &logLeakProbeChecks{pattern: test.row, row: row, wrapHandler: func(_ *Server, next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if r.Method == http.MethodPost && r.URL.Path == logLeakAuthPath {
							logProbeSetupRequest(t, r)
						}
						next.ServeHTTP(w, r)
					})
				}}
				row.probe(t, checks)
			})
		})
	}
}

func TestLogLeakG2cSignedResponseTrailer(t *testing.T) {
	for _, test := range []struct {
		name, row, target string
	}{
		{"handshake", "POST /.well-known/auth", logLeakAuthPath},
		{"signed reply", "GET /svc/", "/svc/"},
	} {
		t.Run(test.name, func(t *testing.T) {
			expectLogLeakProbeFailure(t, "header X-Probe-Echo exposes handshake client nonce", func() {
				row := logLeakRoutes[test.row]
				require.NotNil(t, row.probe)
				checks := &logLeakProbeChecks{pattern: test.row, row: row, wrapHandler: func(_ *Server, next http.Handler) http.Handler {
					return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						if !strings.HasPrefix(r.URL.Path, test.target) {
							next.ServeHTTP(w, r)
							return
						}
						rec := httptest.NewRecorder()
						next.ServeHTTP(rec, r)
						maps.Copy(w.Header(), rec.Header())
						nonce := rec.Header().Get(brc104.HeaderYourNonce)
						if rec.Code == http.StatusOK {
							require.NotEmpty(t, nonce)
							w.Header().Del("Content-Length")
							w.Header().Set("Trailer", "X-Probe-Echo")
						}
						w.WriteHeader(rec.Code)
						_, err := w.Write(rec.Body.Bytes())
						require.NoError(t, err)
						if rec.Code == http.StatusOK {
							w.Header().Set("X-Probe-Echo", nonce)
						}
					})
				}}
				row.probe(t, checks)
			})
		})
	}
}
