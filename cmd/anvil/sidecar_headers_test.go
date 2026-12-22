package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func TestSidecarHeaderAdminAndCLIParity(t *testing.T) {
	dir := t.TempDir()
	reg := sidecar.New(dir, nil)
	srv := api.NewServer(api.ServerConfig{AuthToken: "operator-token"})
	t.Cleanup(srv.Close)
	srv.SetSidecars(reg)
	node := httptest.NewServer(srv.Handler())
	t.Cleanup(node.Close)
	configPath := filepath.Join(dir, "anvil.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("[node]\ndata_dir = %q\napi_listen = %q\n[api]\nauth_token = %q\n",
		dir, strings.TrimPrefix(node.URL, "http://"), "operator-token")), 0600))
	const base = `{"name":"test","upstream":"http://127.0.0.1:1"`
	const initial = base + `,"request_headers":["Range"],"response_headers":["Content-Range","Location"]}`
	const edited = base + `,"request_headers":["X-Client"],"response_headers":["X-Worker"]}`
	create := httptest.NewRequest(http.MethodPost, "/admin/sidecars", strings.NewReader(initial))
	create.Header.Set("Authorization", "Bearer operator-token")
	create.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, create)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	file := filepath.Join(dir, "entry.json")
	cli := func(args ...string) any {
		t.Helper()
		return cliJSONValue(t, func() { cmdSidecar(append(args, "--json", "--config", configPath)) })
	}
	list := func() map[string]any {
		return adminRouteValue(t, srv, "operator-token", "/admin/sidecars").(map[string]any)
	}
	check := func(request, response []any) {
		t.Helper()
		admin := list()
		require.Equal(t, admin, cli("list"))
		require.Equal(t, admin, cli("status", "test"))
		entry := admin["sidecars"].([]any)[0].(map[string]any)
		require.Equal(t, request, entry["request_headers"])
		require.Equal(t, response, entry["response_headers"])
	}
	check([]any{"Range"}, []any{"Content-Range", "Location"})
	require.NoError(t, os.WriteFile(file, []byte(edited), 0600))
	require.Equal(t, map[string]any{"name": "test"}, cli("set", "test", file))
	check([]any{"X-Client"}, []any{"X-Worker"})
	reload := sidecar.New(dir, nil)
	require.NoError(t, reload.Load())
	require.Equal(t, reg.List(), reload.List())
	state, err := os.ReadFile(filepath.Join(dir, "sidecar-state.json"))
	require.NoError(t, err)
	require.Contains(t, string(state), `"request_headers":["X-Client"]`)
	require.Contains(t, string(state), `"response_headers":["X-Worker"]`)

	require.NoError(t, os.WriteFile(file, []byte(base+`}`), 0600))
	require.Equal(t, map[string]any{"name": "test"}, cli("set", "test", file))
	require.Equal(t, list(), cli("list"))
	entry := list()["sidecars"].([]any)[0].(map[string]any)
	require.NotContains(t, entry, "request_headers")
	require.NotContains(t, entry, "response_headers")
}
