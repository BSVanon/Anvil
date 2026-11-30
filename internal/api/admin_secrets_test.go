package api

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestEveryAdminResponseContainsNoConfiguredSecret(t *testing.T) {
	const (
		token       = "operator-token-sentinel"
		identityWIF = "identity-wif-sentinel"
		walletWIF   = "wallet-wif-sentinel"
		providerKey = "provider-api-key-sentinel"
	)
	extra := `[identity]
wif = "identity-wif-sentinel"
[capabilities]
custom = [{type="remote", wallet_wif="wallet-wif-sentinel", provider_api_key="provider-api-key-sentinel"}]
`
	store, _, dataDir := newAdminSettingsStore(t, nil, `auth_token = "operator-token-sentinel"
`, extra)
	srv := NewServer(ServerConfig{AuthToken: token, Admin: AdminConfig{
		Settings: store, Mode: "standard", Warnings: []string{"recorded warning"},
		RootSitesFile: filepath.Join(dataDir, "root-sites.conf"), OperatorSitesFile: filepath.Join(dataDir, "operator-sites.conf"),
		RegistrationSitesFile: filepath.Join(dataDir, "registrations.conf"),
		UpgradeStatus:         func() (any, error) { return map[string]any{"enabled": false}, nil },
		Restart:               func() {},
	}})
	checks := []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodGet, "/admin/node", ""},
		{http.MethodGet, "/admin/settings", ""},
		{http.MethodPatch, "/admin/settings", `{"set":{"content.serve":"off"}}`},
		{http.MethodPost, "/admin/restart", ""},
		{http.MethodGet, "/admin/sites", ""},
		{http.MethodGet, "/admin/peers", ""},
		{http.MethodGet, "/admin/upgrade", ""},
		{http.MethodGet, "/admin/doctor", ""},
	}
	for _, check := range checks {
		recorder := tokenAdminRequest(srv, check.method, check.path, token, check.body)
		if recorder.Code >= 500 {
			t.Fatalf("%s %s = %d: %s", check.method, check.path, recorder.Code, recorder.Body.String())
		}
		for _, secret := range []string{token, identityWIF, walletWIF, providerKey} {
			if strings.Contains(recorder.Body.String(), secret) {
				t.Fatalf("%s %s leaked %q: %s", check.method, check.path, secret, recorder.Body.String())
			}
		}
		if check.path == "/admin/settings" && check.method == http.MethodGet && strings.Count(recorder.Body.String(), `\u003cset\u003e`) < 4 {
			t.Fatalf("GET /admin/settings did not return four <set> redactions: %s", recorder.Body.String())
		}
	}
}
