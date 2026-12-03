package api

import (
	"crypto/rand"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
)

func TestEveryAdminResponseContainsNoConfiguredSecret(t *testing.T) {
	var (
		token       = rand.Text()
		identityWIF = rand.Text()
		walletWIF   = rand.Text()
		providerKey = rand.Text()
	)
	extra := fmt.Sprintf(`[identity]
	wif = %q
[capabilities]
	custom = [{type="remote", wallet_wif=%q, provider_api_key=%q}]
`, identityWIF, walletWIF, providerKey)
	store, _, dataDir := newAdminSettingsStore(t, nil, fmt.Sprintf("auth_token = %q\n", token), extra)
	srv := NewServer(ServerConfig{AuthToken: token, Admin: AdminConfig{
		Settings: store, Mode: "standard", Warnings: []string{"recorded warning"},
		RootSitesFile: filepath.Join(dataDir, "root-sites.conf"), OperatorSitesFile: filepath.Join(dataDir, "operator-sites.conf"),
		RegistrationSitesFile: filepath.Join(dataDir, "registrations.conf"),
		UpgradeStatus:         func() (any, error) { return map[string]any{"enabled": false}, nil },
		Restart:               func() {},
		Doctor: doctor.Inputs{KnownSecrets: []string{token, identityWIF, walletWIF, providerKey}, LocalResults: []doctor.Result{{
			ID: "status.warning", Status: doctor.StatusWarn,
			Summary: "injected raw error " + providerKey + " " + dataDir,
			Fields:  map[string]any{"item": providerKey},
		}}},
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
		if check.path == "/admin/doctor" && strings.Contains(recorder.Body.String(), dataDir) {
			t.Fatalf("GET /admin/doctor leaked temporary data dir: %s", recorder.Body.String())
		}
		if check.path == "/admin/settings" && check.method == http.MethodGet && strings.Count(recorder.Body.String(), `\u003cset\u003e`) < 4 {
			t.Fatalf("GET /admin/settings did not return four <set> redactions: %s", recorder.Body.String())
		}
	}
}
