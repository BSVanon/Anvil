package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/stretchr/testify/require"
)

func restartSettingsFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "anvil.toml")
	base := fmt.Sprintf("[node]\ndata_dir = %q\n[api]\nauth_token = 'token'\n[content]\nserve = 'all'\n", dir)
	overlay := "[content]\nserve = 'off'\n[monitor]\nping_url = 'https://monitor.invalid/boot-secret'\n"
	require.NoError(t, os.WriteFile(path, []byte(base), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, settings.OverlayFileName), []byte(overlay), 0600))
	return path
}

func bootRestartSettingsFixture(t *testing.T, path string) *api.Server {
	t.Helper()
	cfg, err := config.Load(path)
	require.NoError(t, err)
	rt := &nodeRuntime{cfg: cfg, configPath: path}
	admin := rt.adminConfig()
	admin.Restart = nil // The test invokes the next boot itself.
	srv := api.NewServer(api.ServerConfig{AuthToken: cfg.API.AuthToken, NodeName: cfg.Node.Name,
		Admin: admin, Traffic: api.TrafficConfig{Registry: counters.NewRegistry()}})
	t.Cleanup(srv.Close)
	return srv
}

func restartSettingsRequest(srv *api.Server, method, path, token, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("X-Anvil-Auth", token)
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	srv.Handler().ServeHTTP(res, req)
	return res
}

func patchRestartSettings(t *testing.T, srv *api.Server, body string) {
	t.Helper()
	res := restartSettingsRequest(srv, http.MethodPatch, "/admin/settings", "token", body)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
}

func assertRestartSettingsNode(t *testing.T, srv *api.Server, restartPending bool, keys ...string) {
	t.Helper()
	res := restartSettingsRequest(srv, http.MethodGet, "/admin/node", "token", "")
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.NotContains(t, res.Body.String(), "monitor.invalid")
	var node map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &node))
	require.Equal(t, fmt.Sprint(restartPending), string(node["restart_pending"]))
	if len(keys) == 0 {
		require.NotContains(t, node, "restart_needed_keys")
		return
	}
	require.Contains(t, node, "restart_needed_keys")
	var got []string
	require.NoError(t, json.Unmarshal(node["restart_needed_keys"], &got), res.Body.String())
	require.Equal(t, keys, got)
}

func TestRestartNeededKeysCompareWithBootOverlay(t *testing.T) {
	srv := bootRestartSettingsFixture(t, restartSettingsFixture(t))
	assertRestartSettingsNode(t, srv, false)
	patchRestartSettings(t, srv, `{"set":{"content.serve":"off"}}`)
	assertRestartSettingsNode(t, srv, false)
	patchRestartSettings(t, srv, `{"set":{"content.serve":"all"}}`)
	assertRestartSettingsNode(t, srv, false, "content.serve")
	patchRestartSettings(t, srv, `{"set":{"content.serve":"off"}}`)
	assertRestartSettingsNode(t, srv, false)
	patchRestartSettings(t, srv, `{"unset":["content.serve"]}`) // Effective value falls back to "all".
	assertRestartSettingsNode(t, srv, false, "content.serve")
	patchRestartSettings(t, srv, `{"set":{"content.serve":"off"}}`)
	assertRestartSettingsNode(t, srv, false)
}

func TestRestartNeededKeysSortedAndClearedOnReload(t *testing.T) {
	path := restartSettingsFixture(t)
	srv := bootRestartSettingsFixture(t, path)
	patchRestartSettings(t, srv, `{"set":{"monitor.ping_url":"https://monitor.invalid/saved-secret"}}`)
	patchRestartSettings(t, srv, `{"set":{"storage.draining":true,"content.serve":"all","content.cache_max_bytes":131072}}`)
	keys := []string{"content.cache_max_bytes", "content.serve", "monitor.ping_url"}
	assertRestartSettingsNode(t, srv, false, keys...)
	unauthorized := restartSettingsRequest(srv, http.MethodGet, "/admin/node", "wrong-token", "")
	require.Equal(t, http.StatusUnauthorized, unauthorized.Code)
	require.NotContains(t, unauthorized.Body.String(), "restart_needed_keys")
	restart := restartSettingsRequest(srv, http.MethodPost, "/admin/restart", "token", "")
	require.Equal(t, http.StatusAccepted, restart.Code)
	assertRestartSettingsNode(t, srv, true, keys...)
	assertRestartSettingsNode(t, bootRestartSettingsFixture(t, path), false)
}

func TestInfoShowsRestartNeededKeys(t *testing.T) {
	const body = `{"restart_needed_keys":["content.serve","monitor.ping_url"]}`
	netguard.SetRoundTripperForTest(t, upgradeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
		require.Equal(t, "/admin/node", request.URL.Path)
		require.Equal(t, "Bearer token", request.Header.Get("Authorization"))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	}))
	cfg := &config.Config{Node: config.NodeConfig{APIListen: ":9333"}, API: config.APIConfig{AuthToken: "token"}}
	snapshot := runtimeNodeInfo(cfg)
	require.NotNil(t, snapshot)
	var out bytes.Buffer
	writeInfoWithRuntime(&out, "identity", "address", "token", true, false, snapshot.WithheldSends, snapshot)
	var node map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(out.Bytes(), &node))
	require.Contains(t, node, "restart_needed_keys")
	require.JSONEq(t, `["content.serve","monitor.ping_url"]`, string(node["restart_needed_keys"]))
	out.Reset()
	writeInfoWithRuntime(&out, "identity", "address", "token", false, false, snapshot.WithheldSends, snapshot)
	require.Contains(t, out.String(), "Saved settings waiting for a restart: content.serve, monitor.ping_url\n")
}
