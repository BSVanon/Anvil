package main

import (
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func TestAdminAndCLISidecarParity(t *testing.T) {
	dir := t.TempDir()
	srv := api.NewServer(api.ServerConfig{AuthToken: "operator-token"})
	t.Cleanup(srv.Close)
	reg := sidecar.New(dir, nil)
	srv.SetSidecars(reg)
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	configPath := filepath.Join(dir, "anvil.toml")
	require.NoError(t, os.WriteFile(configPath, []byte(fmt.Sprintf("[node]\ndata_dir = %q\napi_listen = %q\n[api]\nauth_token = %q\n",
		dir, strings.TrimPrefix(server.URL, "http://"), "operator-token")), 0600))
	file := filepath.Join(dir, "service.json")
	cli := func(args ...string) any {
		t.Helper()
		return cliJSONValue(t, func() { cmdSidecar(append(args, "--json", "--config", configPath)) })
	}
	list := func() any { return adminRouteValue(t, srv, "operator-token", "/admin/sidecars") }
	cfg, err := loadConfigCLI(configPath)
	require.NoError(t, err)
	require.Equal(t, list(), cli("list"))
	require.Empty(t, cliSidecarDiagnostics(cfg))

	require.NoError(t, os.WriteFile(file, []byte(`{"name":"test","upstream":"http://127.0.0.1:1"}`), 0600))
	require.Equal(t, map[string]any{"name": "test"}, cli("add", file))
	require.Equal(t, list(), cli("status", "test"))
	rows := cliSidecarDiagnostics(cfg)
	require.Len(t, rows, 1)
	require.Equal(t, sidecar.Diagnostic{Name: "test", OperatorHealth: sidecar.OperatorHealth{Health: "unreachable", LastError: "unavailable"}}, rows[0])
	report := doctor.Collect(t.Context(), doctor.Inputs{Sidecars: rows})
	require.Contains(t, report.Results, doctor.Result{Section: "sidecar", ID: "sidecar.test", Status: doctor.StatusWarn,
		Summary: "check needs attention", Fields: map[string]any{"health": "unreachable", "last_error": "unavailable"}})

	require.NoError(t, os.WriteFile(file, []byte(`{"name":"test","upstream":"http://127.0.0.1:1","description":"updated"}`), 0600))
	require.Equal(t, map[string]any{"name": "test"}, cli("set", "test", file))
	require.Equal(t, list(), cli("list"))
	require.Contains(t, fmt.Sprint(list()), "updated")
	if os.Geteuid() != 0 {
		before := cli("secret", "test").(map[string]any)["secret"].(string)
		after := cli("rotate-secret", "test").(map[string]any)["secret"].(string)
		require.True(t, before != after && len(before) == 64 && len(after) == 64)
		require.True(t, cli("secret", "test").(map[string]any)["secret"] == after)
		require.NotContains(t, fmt.Sprint(list()), after)
	}
	require.Equal(t, map[string]any{"name": "test"}, cli("remove", "test"))
	require.Equal(t, list(), cli("list"))
	require.Empty(t, cliSidecarDiagnostics(cfg))
}
