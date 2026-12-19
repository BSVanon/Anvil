package api

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/sidecar"
)

func TestSidecarZeroScopeParity(t *testing.T) {
	_, identity, wallet := newKeyWallet(t)
	_, operator, operatorWallet := newKeyWallet(t)
	srv := testServerWithConfig(t, func(cfg *ServerConfig) {
		cfg.Wallet, cfg.IdentityPub = wallet, identity
		cfg.Admin.OperatorKeys = []string{operator}
	})
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	registry := sidecar.New(dir, srv.logger)
	control := registry.EnableControl(dir, ":65535")
	t.Cleanup(control.Close)
	srv.SetSidecarControl(control, 0, 0)
	srv.SetSidecars(registry)
	require.NoError(t, registry.Add(sidecar.DefaultEntry("idle", "http://127.0.0.1:1")))

	priced := testServerWithPaymentGate(t, 123)
	t.Cleanup(priced.Close)
	priced.SetSidecars(registry)
	public := httptest.NewServer(srv.Handler())
	t.Cleanup(public.Close)
	paid := httptest.NewServer(priced.Handler())
	t.Cleanup(paid.Close)

	key, _, _ := newKeyWallet(t)
	now := time.Now().Unix()
	env := &envelope.Envelope{Type: "data", Topic: "parity:public", Payload: `{"value":1}`, TTL: 60, Timestamp: now}
	env.Sign(key)
	envelopeJSON, err := json.Marshal(env)
	require.NoError(t, err)
	private := &envelope.Envelope{Type: "data", Topic: "parity:private", Payload: `{"value":2}`, TTL: 60, Timestamp: now, Private: true}
	private.Sign(key)
	require.NoError(t, srv.envelopeStore.Ingest(private))

	golden := make(map[string]parityResponse)
	record := func(name, method, url, token string, body []byte, want int) {
		t.Helper()
		r, err := http.NewRequestWithContext(t.Context(), method, url, bytes.NewReader(body))
		require.NoError(t, err)
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		client := *public.Client()
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		resp, err := client.Do(r)
		require.NoError(t, err)
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.Equal(t, want, resp.StatusCode, "%s: %s", name, data)
		golden[name] = normalizedParityResponse(resp, string(data), env.Key())
	}
	record("public GET", "GET", public.URL+"/", "", nil, http.StatusFound)
	record("public POST", "POST", public.URL+"/data", "", envelopeJSON, http.StatusOK)
	record("operator token", "GET", public.URL+"/admin/ohttp", "test-token", nil, http.StatusOK)
	record("priced 402", "POST", paid.URL+"/data", "", nil, http.StatusPaymentRequired)
	record("private read denied", "GET", public.URL+"/data?topic=parity:private", "", nil, http.StatusOK)
	record("unregistered service", "GET", public.URL+"/svc/unregistered", "", nil, http.StatusNotFound)
	response, body := adminAuthFetch(t, operatorWallet, public.URL+"/admin/ohttp")
	require.Equal(t, http.StatusOK, response.StatusCode)
	golden["BRC-31 admin mount"] = normalizedParityResponse(response, body, env.Key())

	actual, err := json.MarshalIndent(golden, "", "  ")
	require.NoError(t, err)
	actual = append(actual, '\n')
	path := filepath.Join("testdata", "zero_scope_82b67910.json")
	expected, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(expected), string(actual))
}

type parityResponse struct {
	Status int
	Header http.Header
	Body   string
}

// Normalize per-run wire values in one place. The envelope key is derived
// from the signed test envelope and BRC-31 response auth fields use fresh
// session nonces, request IDs, signatures and fixture identities.
func normalizedParityResponse(r *http.Response, body, envelopeKey string) parityResponse {
	headers := r.Header.Clone()
	for _, name := range []string{"Date", "X-Bsv-Auth-Identity-Key", "X-Bsv-Auth-Nonce",
		"X-Bsv-Auth-Your-Nonce", "X-Bsv-Auth-Request-Id", "X-Bsv-Auth-Signature"} {
		if headers.Get(name) != "" {
			headers.Set(name, "<volatile>")
		}
	}
	body = strings.ReplaceAll(body, `"key":"`+envelopeKey+`"`, `"key":"<envelope key>"`)
	return parityResponse{Status: r.StatusCode, Header: headers, Body: body}
}
