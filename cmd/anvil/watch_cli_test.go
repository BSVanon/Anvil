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
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/sitewatch"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/stretchr/testify/require"
)

func checkWatchCLIParity(t *testing.T) {
	const name, token = "watched.example", "test-operator-token"
	root := t.TempDir()
	origin, latest := fmt.Sprintf("%064x_0", 1), fmt.Sprintf("%064x_0", 2)
	runtime := &nodeRuntime{cfg: &config.Config{
		Node: config.NodeConfig{DataDir: root},
		Ops: config.OpsConfig{
			WatchVersionHold: "24h",
			WatchSites:       []config.WatchSiteConfig{{Name: name, Origin: origin}},
		},
	}}
	admin := runtime.adminConfig()
	require.NoError(t, runtime.watch.store.Observe(name, sitewatch.Latest{Outpoint: origin}))
	require.NoError(t, runtime.watch.store.Observe(name, sitewatch.Latest{Outpoint: latest, Seq: 1}))
	runtime.watch.runner.Store(sitewatch.NewRunner(runtime.watch.store, sitewatch.RunnerConfig{}))
	srv := api.NewServer(api.ServerConfig{AuthToken: token, Admin: admin})
	t.Cleanup(srv.Close)
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	key, err := ec.NewPrivateKey()
	require.NoError(t, err)
	configPath := filepath.Join(root, "anvil.toml")
	raw := fmt.Sprintf("[node]\ndata_dir = %q\napi_listen = %q\n[api]\nauth_token = %q\n[identity]\nwif = %q\n[bsv]\nnodes = []\n[arc]\nenabled = false\n",
		root, strings.TrimPrefix(server.URL, "http://"), token, key.Wif())
	require.NoError(t, os.WriteFile(configPath, []byte(raw), 0600))

	req := httptest.NewRequest(http.MethodGet, "/admin/watch", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	srv.Handler().ServeHTTP(response, req)
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), latest)
	run := func(args ...string) (stdout, stderr string, code int) {
		t.Helper()
		stdout = captureStdout(t, func() {
			stderr, code = runCaptured(t, func() {
				require.True(t, dispatch(append(args, "-config", configPath)))
			})
		})
		return stdout, stderr, code
	}
	stdout, stderr, code := run("watch", "status", "--json")
	require.Equal(t, -1, code, stderr)
	require.Equal(t, response.Body.String(), stdout)
	stdout, stderr, code = run("watch", "status")
	require.Equal(t, -1, code, stderr)
	require.Equal(t, fmt.Sprintf("%s state=new_version latest=%s acked=%s unacked=1 complete=false code=\n", name, latest, origin), stdout)
	stdout, stderr, code = run("watch", "ack", name, origin)
	require.Equal(t, 1, code)
	require.Contains(t, stderr, "ERR_WATCH_ACK_STALE")
	require.Empty(t, stdout)
	stdout, stderr, code = run("watch", "ack", name, latest)
	require.Equal(t, -1, code, stderr)
	require.Equal(t, "acked=true durable=true already=false\n", stdout)
}
