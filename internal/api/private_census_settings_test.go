package api

import (
	"net/http"
	"testing"
)

func TestAdminSettingsAcceptsPrivateCensusFalse(t *testing.T) {
	store, _, _ := newAdminSettingsStore(t, nil, "", "")
	server := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
	t.Cleanup(server.Close)
	response := tokenAdminRequest(server, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"mesh.private_census":false}}`)
	if response.Code != http.StatusOK {
		t.Fatalf("settings patch = %d %s", response.Code, response.Body.String())
	}
	entry, err := store.Get("mesh.private_census")
	if enabled, typed := entry.Value.(bool); err != nil || !typed || enabled {
		t.Fatalf("mesh.private_census entry = %#v, error=%v", entry, err)
	}
}
