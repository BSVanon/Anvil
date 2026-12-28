package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func newAdminSettingsStore(t *testing.T, operatorKeys []string, apiExtra, extra string) (*settings.Store, string, string) {
	t.Helper()
	dataDir := t.TempDir()
	path := filepath.Join(t.TempDir(), "node.toml")
	literal, _ := settings.TOMLLiteral(operatorKeys)
	body := fmt.Sprintf("[node]\ndata_dir = %q\n[api]\noperator_keys = %s\n%s[content]\nserve = \"all\"\n%s", dataDir, literal, apiExtra, extra)
	if err := os.WriteFile(path, []byte(body), 0640); err != nil {
		t.Fatal(err)
	}
	store := settings.NewStore(path, config.Config{}, func(raw []byte) (any, error) { return config.Parse(raw) })
	return store, path, dataDir
}

func tokenAdminRequest(srv *Server, method, path, token, body string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("X-Anvil-Auth", token)
	recorder := httptest.NewRecorder()
	srv.Handler().ServeHTTP(recorder, request)
	return recorder
}

func authAdminRequest(t *testing.T, wallet sdkwallet.Interface, method, target string, payload any) int {
	t.Helper()
	var body []byte
	if payload != nil {
		body, _ = json.Marshal(payload)
	}
	response, err := authhttp.New(wallet).Fetch(context.Background(), target, &authhttp.SimplifiedFetchRequestOptions{
		Method: method, Headers: map[string]string{"Content-Type": "application/json"}, Body: body,
	})
	if err != nil {
		t.Fatalf("AuthFetch %s: %v", target, err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, response.Body)
	return response.StatusCode
}

func TestAdminSettingsPatchUsesOverlayAndReportsApplies(t *testing.T) {
	store, _, dataDir := newAdminSettingsStore(t, nil, "", "")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
	recorder := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", "{\"set\":{\"content.serve\":\"off\"}}")
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"applies":"restart"`) {
		t.Fatalf("settings patch = %d %s", recorder.Code, recorder.Body.String())
	}
	cacheBudget := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"content.cache_max_bytes":131072}}`)
	if cacheBudget.Code != http.StatusOK || !strings.Contains(cacheBudget.Body.String(), `"applies":"restart"`) {
		t.Fatalf("cache budget patch = %d %s", cacheBudget.Code, cacheBudget.Body.String())
	}
	overlay, err := os.ReadFile(filepath.Join(dataDir, settings.OverlayFileName))
	if err != nil || !bytes.Contains(overlay, []byte("serve = \"off\"")) || !bytes.Contains(overlay, []byte("cache_max_bytes = 131072")) {
		t.Fatalf("overlay = %q, err %v", overlay, err)
	}
	rootOnly := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", "{\"set\":{\"identity.wif\":\"secret\"}}")
	if rootOnly.Code != http.StatusBadRequest || strings.Contains(rootOnly.Body.String(), "secret") {
		t.Fatalf("root-only patch = %d %s", rootOnly.Code, rootOnly.Body.String())
	}
	empty := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", "{\"set\":{\"api.operator_keys\":[]}}")
	if empty.Code != http.StatusBadRequest {
		t.Fatalf("empty operator keys status = %d, want 400", empty.Code)
	}
	key := "02" + strings.Repeat("11", 32)
	setKey := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"api.operator_keys":["`+key+`"]}}`)
	if setKey.Code != http.StatusOK {
		t.Fatalf("set operator key = %d %s", setKey.Code, setKey.Body.String())
	}
	clearKey := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"unset":["api.operator_keys"]}`)
	if clearKey.Code != http.StatusBadRequest {
		t.Fatalf("unset last operator key = %d, want 400: %s", clearKey.Code, clearKey.Body.String())
	}
	entry, _ := store.Get("api.operator_keys")
	if keys, ok := jsonStringSlice(entry.Value); !ok || len(keys) != 1 || keys[0] != key {
		t.Fatalf("refused clear changed effective operator keys: %#v", entry.Value)
	}
}

func TestAdminSettingsPatchInvalidValueNamesOnlySettableKey(t *testing.T) {
	store, _, _ := newAdminSettingsStore(t, nil, "", "")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
	for _, tc := range []struct {
		key, value, message string
	}{
		{"ops.watch_sites", "null", "settings change refused: ops.watch_sites"},
		{"ops.watch_sites", `{"name":"private-sentinel.example"}`, "settings change refused: ops.watch_sites"},
		{"ops.watch_sites", `[{"name":null}]`, "settings change refused: ops.watch_sites"},
		{"ops.watch_sites.private-sentinel", "null", "invalid settings value"},
		{"ops.watch_sites.private-sentinel", `{"name":"private-sentinel.example"}`, "settings change refused"},
		{"ops.watch_sites.name", "null", "invalid settings value"},
		{"identity.wif", "null", "root-only setting"},
	} {
		t.Run(tc.key+"/"+tc.value, func(t *testing.T) {
			body := fmt.Sprintf(`{"set":{%q:%s}}`, tc.key, tc.value)
			recorder := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", body)
			want := fmt.Sprintf("{\"error\":%q}\n", tc.message)
			if recorder.Code != http.StatusBadRequest || recorder.Body.String() != want {
				t.Fatalf("settings patch = %d %s, want 400 %s", recorder.Code, recorder.Body.String(), want)
			}
		})
	}
}

func TestAdminSettingsPatchAcceptsTrimmedAssignmentKey(t *testing.T) {
	store, _, dataDir := newAdminSettingsStore(t, nil, "", "")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
	t.Cleanup(srv.Close)
	recorder := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{" ops.peer_silence_after ":"30m"}}`)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"key":"ops.peer_silence_after"`) {
		t.Fatalf("settings patch = %d %s, want 200 and the canonical key", recorder.Code, recorder.Body.String())
	}
	overlay, err := os.ReadFile(filepath.Join(dataDir, settings.OverlayFileName))
	if err != nil || !bytes.Contains(overlay, []byte(`peer_silence_after = "30m"`)) {
		t.Fatalf("overlay = %q, err %v, want the persisted 30m setting", overlay, err)
	}
}

func TestAdminSettingsPatchSetsTollQuoteLimit(t *testing.T) {
	store, _, dataDir := newAdminSettingsStore(t, nil, "", "")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
	recorder := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"capbox.toll_quotes_per_ip_per_minute":7}}`)
	if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), `"applies":"restart"`) {
		t.Fatalf("settings patch = %d %s", recorder.Code, recorder.Body.String())
	}
	overlay, err := os.ReadFile(filepath.Join(dataDir, settings.OverlayFileName))
	if err != nil || !bytes.Contains(overlay, []byte("toll_quotes_per_ip_per_minute = 7")) {
		t.Fatalf("overlay = %q, err %v", overlay, err)
	}
}

func TestAdminSettingsPatchReplacesCustomCapabilities(t *testing.T) {
	store, _, _ := newAdminSettingsStore(t, nil, "", "")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
	t.Cleanup(srv.Close)
	first := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"capabilities.custom":[{"type":"terms","url":"https://first.invalid"},{"type":"other"}]}}`)
	if first.Code != http.StatusOK {
		t.Fatalf("first custom patch = %d %s", first.Code, first.Body.String())
	}
	second := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"capabilities.custom":[{"type":"terms","url":"https://second.invalid"}]}}`)
	if second.Code != http.StatusOK {
		t.Fatalf("replacement custom patch = %d %s", second.Code, second.Body.String())
	}
	entry, err := store.Get("capabilities.custom")
	if err != nil {
		t.Fatal(err)
	}
	custom, ok := entry.Value.([]interface{})
	item, itemOK := map[string]interface{}(nil), false
	if ok && len(custom) == 1 {
		item, itemOK = custom[0].(map[string]interface{})
	}
	if !ok || !itemOK || item["url"] != "https://second.invalid" {
		t.Fatalf("custom capabilities = %#v, want only replacement", entry.Value)
	}
	read := tokenAdminRequest(srv, http.MethodGet, "/admin/settings", "token", "")
	var entries []settings.Entry
	if err := json.Unmarshal(read.Body.Bytes(), &entries); read.Code != http.StatusOK || err != nil {
		t.Fatalf("read custom capabilities = %d %s (%v)", read.Code, read.Body.String(), err)
	}
	for _, entry := range entries {
		if entry.Key == "capabilities.custom" && reflect.DeepEqual(entry.Value, []any{map[string]any{"type": "terms", "url": "https://second.invalid"}}) {
			return
		}
	}
	t.Fatalf("readback did not exactly retain replacement: %s", read.Body.String())
}

func TestAdminSettingsMayUnsetOverlayOperatorKeysWhenBaseRemainsNonEmpty(t *testing.T) {
	key := "03" + strings.Repeat("22", 32)
	store, _, _ := newAdminSettingsStore(t, []string{key}, "", "")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store, OperatorKeys: []string{key}}})
	recorder := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"unset":["api.operator_keys"]}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("unset with nonempty base = %d %s", recorder.Code, recorder.Body.String())
	}
	if got := srv.admin.keys(); len(got) != 1 || got[0] != key {
		t.Fatalf("live operator keys = %v, want base key", got)
	}
}

func TestAdminSettingsPatchReceiveOnlyMeshClassOmitsExposureAndReloadsPrivate(t *testing.T) {
	store, path, dataDir := newAdminSettingsStore(t, nil, "", "")
	srv := NewServer(ServerConfig{AuthToken: "token", Admin: AdminConfig{Settings: store}})
	peer := "0231600bb272175e990e1639cba5c8f0a8e8c820c7c1b446d2301b0950957f9f66"
	body := `{"set":{"mesh.classes":[{"name":"receive","peers":["` + peer + `"],"receive_topics":["app:"]}]}}`
	if recorder := tokenAdminRequest(srv, http.MethodPatch, "/admin/settings", "token", body); recorder.Code != http.StatusOK {
		t.Fatalf("settings patch = %d %s", recorder.Code, recorder.Body.String())
	}
	overlay, err := os.ReadFile(filepath.Join(dataDir, settings.OverlayFileName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(overlay), "exposure") {
		t.Fatalf("overlay renders omitted exposure: %s", overlay)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Mesh.Classes[0].Exposure; got != "private" {
		t.Fatalf("reloaded exposure = %q, want private", got)
	}
}

func TestAdminOperatorKeyRotationRevokesImmediately(t *testing.T) {
	_, nodeHex, nodeWallet := newKeyWallet(t)
	_, oldHex, oldWallet := newKeyWallet(t)
	_, newHex, newWallet := newKeyWallet(t)
	store, _, _ := newAdminSettingsStore(t, []string{oldHex}, "", "")
	srv := NewServer(ServerConfig{
		Wallet: nodeWallet, IdentityPub: nodeHex,
		Admin: AdminConfig{Settings: store, OperatorKeys: []string{oldHex}},
	})
	t.Cleanup(srv.Close)
	server := httptest.NewServer(srv.Handler())
	defer server.Close()
	status := authAdminRequest(t, oldWallet, http.MethodPatch, server.URL+"/admin/settings", map[string]any{
		"set": map[string]any{"api.operator_keys": []string{newHex}},
	})
	if status != http.StatusOK {
		t.Fatalf("rotation status = %d, want 200", status)
	}
	if status = authAdminRequest(t, oldWallet, http.MethodGet, server.URL+"/admin/node", nil); status != http.StatusForbidden {
		t.Fatalf("old key after rotation = %d, want 403", status)
	}
	if status = authAdminRequest(t, newWallet, http.MethodGet, server.URL+"/admin/node", nil); status != http.StatusOK {
		t.Fatalf("new key after rotation = %d, want 200", status)
	}
}
