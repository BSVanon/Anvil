package api

import (
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

func TestEveryAdminBodyRouteRejectsOversizeBody(t *testing.T) {
	store, _, dataDir := newAdminSettingsStore(t, nil, "", "")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{
		Settings: store, RootSitesFile: filepath.Join(dataDir, "root.conf"),
		OperatorSitesFile: filepath.Join(dataDir, "operator.conf"), RegistrationSitesFile: filepath.Join(dataDir, "registrations.conf"),
	}})
	oversize := `"` + strings.Repeat("x", maxAdminJSONBody+1)
	for _, test := range []struct {
		name   string
		method string
		path   string
	}{
		{"settings patch", http.MethodPatch, "/admin/settings"},
		{"site add", http.MethodPost, "/admin/sites"},
		{"site remove", http.MethodDelete, "/admin/sites/oversize.invalid"},
		{"peer add", http.MethodPost, "/admin/peers"},
		{"peer remove", http.MethodDelete, "/admin/peers"},
		{"peer remove by identity", http.MethodDelete, "/admin/peers/" + strings.Repeat("0", 66)},
		{"restart", http.MethodPost, "/admin/restart"},
	} {
		t.Run(test.name, func(t *testing.T) {
			response := tokenAdminRequest(srv, test.method, test.path, "token", oversize)
			if response.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("status = %d, want 413: %s", response.Code, response.Body.String())
			}
		})
	}
}
