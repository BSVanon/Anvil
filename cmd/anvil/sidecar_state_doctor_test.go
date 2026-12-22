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
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func TestUnifiedStateDoctorReportsAndClearsFault(t *testing.T) {
	dir := t.TempDir()
	r := sidecar.New(dir, nil)
	require.NoError(t, r.Add(sidecar.DefaultEntry("worker", "http://127.0.0.1:1")))
	srv := api.NewServer(api.ServerConfig{AuthToken: "operator-token"})
	t.Cleanup(srv.Close)
	srv.SetSidecars(r)
	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	conf := filepath.Join(dir, "anvil.toml")
	require.NoError(t, os.WriteFile(conf, []byte(fmt.Sprintf("[node]\ndata_dir = %q\napi_listen = %q\n[api]\nauth_token = %q\n",
		dir, strings.TrimPrefix(server.URL, "http://"), "operator-token")), 0600))
	cfg, err := loadConfigCLI(conf)
	require.NoError(t, err)
	path := filepath.Join(dir, "sidecar-state.json")
	// A portable test: the fallback keeps the fixture runnable on v3.10.1.
	good, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		path = filepath.Join(dir, "sidecars.json")
		good, err = os.ReadFile(path)
	}
	require.NoError(t, err)
	for _, tc := range []struct {
		code string
		mode os.FileMode
	}{
		{"ERR_SIDECAR_STATE_DAMAGED", 0600},
		{"ERR_SIDECAR_STATE_UNREADABLE", 0644},
	} {
		t.Run(tc.code, func(t *testing.T) {
			const damaged = "invalid-private-fixture"
			require.NoError(t, os.WriteFile(path, []byte(damaged), 0600))
			require.NoError(t, os.Chmod(path, tc.mode))
			require.Error(t, r.Load())
			result := fmt.Sprint(adminRouteValue(t, srv, "operator-token", "/admin/doctor"))
			require.Contains(t, result, "sidecar.state_file")
			require.Contains(t, result, tc.code)
			require.NotContains(t, result, damaged)
			require.NotContains(t, result, dir)
			require.Contains(t, captureStdout(t, func() { printSidecarDoctor(cfg) }), tc.code)
			require.Contains(t, captureStdout(t, func() { cmdDoctor([]string{"--json", "--config", conf}) }), tc.code)
			saved, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, damaged, string(saved))
			require.NoError(t, os.Chmod(path, 0600))
			require.NoError(t, os.WriteFile(path, good, 0600))
			require.NoError(t, r.Load())
			result = fmt.Sprint(adminRouteValue(t, srv, "operator-token", "/admin/doctor"))
			require.NotContains(t, result, "sidecar.state_file")
			require.Contains(t, result, "sidecar.worker")
		})
	}
}

func TestNativeSidecarStateMissingAtRestart(t *testing.T) {
	dir := t.TempDir()
	const token = "operator-token"
	const topic = "tm_sample"
	const reason = "ERR_SIDECAR_STATE_MISSING"
	open := func() *sidecar.Registry {
		r := sidecar.New(dir, nil)
		r.SetBindingCatalog(sidecar.BindingCatalog{AdmissionTopics: map[string]bool{topic: true}})
		return r
	}

	r := open()
	require.NoError(t, r.Load())
	require.False(t, r.AdmissionPaused(topic))
	path := filepath.Join(dir, "sidecar-state.json")
	require.NoFileExists(t, path)
	srv := api.NewServer(api.ServerConfig{AuthToken: token})
	t.Cleanup(srv.Close)
	srv.SetSidecars(r)
	add := httptest.NewRequest(http.MethodPost, "/admin/sidecars",
		strings.NewReader(`{"name":"worker","upstream":"http://127.0.0.1:1","admission_topics":["tm_sample"]}`))
	add.Header.Set("X-Anvil-Auth", token)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, add)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	worker, ok := r.Get("worker")
	require.True(t, ok)
	require.NoError(t, os.Rename(path, path+".held"))

	restarted := open()
	srv.SetSidecars(restarted)
	require.EqualError(t, restarted.Load(), reason)
	require.True(t, restarted.AdmissionPaused(topic))
	reservation, failure := restarted.Reserve(httptest.NewRequest(http.MethodGet, "/svc/worker/", nil), worker)
	require.Nil(t, reservation)
	require.Equal(t, http.StatusServiceUnavailable, failure.Status)
	result := fmt.Sprint(adminRouteValue(t, srv, token, "/admin/doctor"))
	require.Contains(t, result, "sidecar.state_file")
	require.Contains(t, result, reason)
	require.Equal(t, reason, sidecar.OfflineStateCode(dir))
	var cfg config.Config
	cfg.Node.DataDir = dir
	output := captureStdout(t, func() { printSidecarDoctor(&cfg) })
	require.Contains(t, output, "sidecar.state_file")
	require.Contains(t, output, reason)
	require.EqualError(t, restarted.Add(sidecar.DefaultEntry("other", "http://127.0.0.1:2")), reason)
	require.NoFileExists(t, path)

	require.NoError(t, os.Rename(path+".held", path))
	require.NoError(t, restarted.Load())
	require.True(t, restarted.HasAdmissionBinding(topic))
	require.False(t, restarted.AdmissionPaused(topic))
	require.Empty(t, sidecar.OfflineStateCode(dir))
	result = fmt.Sprint(adminRouteValue(t, srv, token, "/admin/doctor"))
	require.NotContains(t, result, "sidecar.state_file")
	require.Contains(t, result, "sidecar.worker")
}
