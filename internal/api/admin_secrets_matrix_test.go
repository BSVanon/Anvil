package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestAdminNoSecretsResponseMatrix(t *testing.T) {
	const (
		wifSentinel      = "wif-secret-sentinel"
		tokenSentinel    = "token-secret-sentinel"
		providerSentinel = "provider-secret-sentinel"
		tlsSentinel      = "tls-secret-sentinel"
		walletSentinel   = "wallet-secret-sentinel"
	)
	secrets := []string{wifSentinel, tokenSentinel, providerSentinel, tlsSentinel, walletSentinel}
	extra := `[identity]
wif = "wif-secret-sentinel"
[capabilities]
custom = [{type="remote", provider_api_key="provider-secret-sentinel", client_tls_key="tls-secret-sentinel", wallet_wif="wallet-secret-sentinel"}]
`
	store, _, dataDir := newAdminSettingsStore(t, nil, `auth_token = "token-secret-sentinel"
`, extra)
	root := filepath.Join(dataDir, "root.conf")
	writeAdminSiteFile(t, root, "domain root.invalid\n")
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, _, nonOperatorWallet := newKeyWallet(t)
	srv := NewServer(ServerConfig{Wallet: nodeWallet, IdentityPub: nodeHex, AuthToken: tokenSentinel, Admin: AdminConfig{
		Settings: store, Mode: "gateway", Warnings: []string{"recorded warning"}, RootSitesFile: root,
		OperatorSitesFile: filepath.Join(dataDir, "operator.conf"), RegistrationSitesFile: filepath.Join(dataDir, "registrations.conf"),
		UpgradeStatus: func() (any, error) { return map[string]any{"enabled": false}, nil }, Restart: func() {},
	}})
	t.Cleanup(srv.Close)

	check := func(name string, status int, body string, headers http.Header, want int) {
		t.Helper()
		if status != want {
			t.Errorf("%s status = %d, want %d: %s", name, status, want, body)
		}
		wire := body + fmt.Sprint(headers)
		for _, secret := range secrets {
			if strings.Contains(wire, secret) {
				t.Errorf("%s leaked %q in response body or headers: %s", name, secret, wire)
			}
		}
	}
	tokenCall := func(name, method, path, body string, want int) {
		t.Helper()
		response := tokenAdminRequest(srv, method, path, tokenSentinel, body)
		check(name, response.Code, response.Body.String(), response.Header(), want)
	}

	for _, path := range []string{"/admin/node", "/admin/settings", "/admin/sites", "/admin/peers", "/admin/upgrade", "/admin/doctor"} {
		tokenCall("GET "+path, http.MethodGet, path, "", http.StatusOK)
	}
	tokenCall("GET tx list unconfigured", http.MethodGet, "/admin/tx", "", http.StatusConflict)
	tokenCall("GET tx check unconfigured", http.MethodGet, "/admin/tx/"+strings.Repeat("0", 64), "", http.StatusConflict)
	tokenCall("PUT tx unconfigured", http.MethodPut, "/admin/tx/"+strings.Repeat("0", 64), "", http.StatusConflict)
	tokenCall("POST tx unconfigured", http.MethodPost, "/admin/tx", `{"txs":[]}`, http.StatusConflict)
	tokenCall("PATCH settings", http.MethodPatch, "/admin/settings", `{"set":{"content.serve":"off"}}`, http.StatusOK)
	tokenCall("POST restart", http.MethodPost, "/admin/restart", "", http.StatusAccepted)
	tokenCall("POST site", http.MethodPost, "/admin/sites", `{"entry":"added.invalid"}`, http.StatusCreated)
	tokenCall("DELETE site", http.MethodDelete, "/admin/sites/added.invalid", "", http.StatusOK)
	peer := "02" + strings.Repeat("44", 32)
	peerBody := `{"pubkey":"` + peer + `","mesh_url":"wss://peer.invalid/mesh","overlay_url":"https://peer.invalid"}`
	tokenCall("POST peer for path delete", http.MethodPost, "/admin/peers", peerBody, http.StatusOK)
	tokenCall("DELETE peer path", http.MethodDelete, "/admin/peers/"+peer, "", http.StatusOK)
	tokenCall("POST peer for body delete", http.MethodPost, "/admin/peers", peerBody, http.StatusOK)
	tokenCall("DELETE peer body", http.MethodDelete, "/admin/peers", `{"pubkey":"`+peer+`"}`, http.StatusOK)

	unauthenticated := httptest.NewRecorder()
	srv.Handler().ServeHTTP(unauthenticated, httptest.NewRequest(http.MethodGet, "/admin/node", nil))
	check("401", unauthenticated.Code, unauthenticated.Body.String(), unauthenticated.Header(), http.StatusUnauthorized)
	status, body, headers := directAdminFetchResponse(t, directAdminClient(nonOperatorWallet, srv), http.MethodGet, "/admin/node", nil, nil)
	check("403", status, body, headers, http.StatusForbidden)
	tokenCall("400", http.MethodPatch, "/admin/settings", `{"set":{"identity.wif":"not returned"}}`, http.StatusBadRequest)
	tokenCall("404", http.MethodDelete, "/admin/sites/missing.invalid", "", http.StatusNotFound)
	tokenCall("409", http.MethodDelete, "/admin/sites/root.invalid", "", http.StatusConflict)
	tokenCall("413", http.MethodPost, "/admin/restart", strings.Repeat("x", maxAdminJSONBody+1), http.StatusRequestEntityTooLarge)
	tokenCall("400 tx", http.MethodPost, "/admin/tx", `{"txs":["bad"]}`, http.StatusBadRequest)
	limited, _ := newAdminTxServer(t, tokenSentinel, 1)
	limitedResponse := tokenAdminRequest(limited, http.MethodPut, "/admin/tx/"+strings.Repeat("0", 64), tokenSentinel, "xx")
	check("413 tx", limitedResponse.Code, limitedResponse.Body.String(), limitedResponse.Header(), http.StatusRequestEntityTooLarge)

	failing := NewServer(ServerConfig{AuthToken: tokenSentinel, Admin: AdminConfig{
		UpgradeStatus: func() (any, error) { return nil, fmt.Errorf("provider failed: %s", providerSentinel) },
	}})
	providerFailure := tokenAdminRequest(failing, http.MethodGet, "/admin/upgrade", tokenSentinel, "")
	check("provider failure", providerFailure.Code, providerFailure.Body.String(), providerFailure.Header(), http.StatusServiceUnavailable)
}
