package api

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func jsonShape(t *testing.T, value any) any {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	var shape any
	if err := json.Unmarshal(raw, &shape); err != nil {
		t.Fatal(err)
	}
	return shape
}

func TestAdminReadRoutesMatchTheirCLIDataProviders(t *testing.T) {
	store, _, dataDir := newAdminSettingsStore(t, nil, "", "")
	root := filepath.Join(dataDir, "root.conf")
	operator := filepath.Join(dataDir, "operator.conf")
	registrations := filepath.Join(dataDir, "registrations.conf")
	if err := os.WriteFile(root, []byte("domain root.example\n"), 0640); err != nil {
		t.Fatal(err)
	}
	upgrade := map[string]any{"enabled": true, "current_version": "test"}
	srv := NewServer(ServerConfig{AuthToken: "token", NodeName: "node", IdentityPub: "public-identity", Admin: AdminConfig{
		Settings: store, Mode: "gateway", Warnings: []string{"warning"},
		RootSitesFile: root, OperatorSitesFile: operator, RegistrationSitesFile: registrations,
		UpgradeStatus: func() (any, error) { return upgrade, nil },
		UpgradePatch:  func(*bool, *int64) (any, error) { return upgrade, nil },
	}})
	settingsData, _ := store.Show()
	sitesData, _ := srv.adminSiteEntries(context.Background())
	peersData, _ := srv.readAdminPeers()
	tests := []struct {
		path string
		cli  string
		want any
	}{
		{"/admin/settings", "anvil config show", settingsData},
		{"/admin/sites", "anvil gateway site list", sitesData},
		{"/admin/peers", "anvil gateway peer list", peersData},
		{"/admin/upgrade", "anvil upgrade auto status --json", upgrade},
		{"/admin/doctor", "anvil doctor --no-fix", map[string]any{
			"healthy": true, "checks": []any{}, "config_warnings": []any{"warning"}, "runtime_warnings": []any{},
		}},
	}
	for _, test := range tests {
		t.Run(test.cli, func(t *testing.T) {
			recorder := tokenAdminRequest(srv, http.MethodGet, test.path, "token", "")
			if recorder.Code != http.StatusOK {
				t.Fatalf("%s status = %d: %s", test.path, recorder.Code, recorder.Body.String())
			}
			var got any
			if err := json.Unmarshal(recorder.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if want := jsonShape(t, test.want); !reflect.DeepEqual(got, want) {
				t.Fatalf("route data = %#v, %s data = %#v", got, test.cli, want)
			}
		})
	}
	patch := tokenAdminRequest(srv, http.MethodPatch, "/admin/upgrade", "token", `{"enabled":true}`)
	if patch.Code != http.StatusOK {
		t.Fatalf("upgrade PATCH parity status=%d body=%s", patch.Code, patch.Body.String())
	}
	var patched any
	if err := json.Unmarshal(patch.Body.Bytes(), &patched); err != nil || !reflect.DeepEqual(patched, jsonShape(t, upgrade)) {
		t.Fatalf("upgrade PATCH data=%#v err=%v", patched, err)
	}

	node := tokenAdminRequest(srv, http.MethodGet, "/admin/node", "token", "")
	var nodeData map[string]any
	_ = json.Unmarshal(node.Body.Bytes(), &nodeData)
	for key, want := range map[string]any{"name": "node", "mode": "gateway", "identity_key": "public-identity"} {
		if nodeData[key] != want {
			t.Errorf("anvil info parity: %s = %#v, want %#v", key, nodeData[key], want)
		}
	}
}
