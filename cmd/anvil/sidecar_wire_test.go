package main

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/stretchr/testify/require"
)

func TestRejectedSidecarRegistryStartup(t *testing.T) {
	const dataDirEnv = "ANVIL_SIDECAR_RESTART_TEST_DIR"
	if dir := os.Getenv(dataDirEnv); dir != "" {
		rt := &nodeRuntime{
			cfg:          &config.Config{Node: config.NodeConfig{DataDir: dir}},
			logger:       slog.New(slog.NewTextHandler(os.Stderr, nil)),
			declaredBoot: operations.State{Loaded: []operations.Entry{{Manager: "tm_bound"}}},
		}
		rt.loadSidecars()
		require.True(t, rt.sidecars.AdmissionPaused("tm_bound"))
		return
	}
	for _, tc := range []struct {
		name string
		bad  string
	}{
		{name: "empty saved policy"},
		{name: "unreadable saved policy", bad: "invalid"},
		{name: "short saved policy", bad: "[null]"},
		{name: "extra saved slot", bad: "[null,null,null]"},
		{name: "malformed slot", bad: "[null,{}]"},
		{name: "null binding name", bad: "[null,[null]]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.bad == "" {
				reg := sidecar.New(dir, nil)
				reg.SetBindingCatalog(sidecar.BindingCatalog{AdmissionTopics: map[string]bool{"tm_bound": true}})
				entry := sidecar.DefaultEntry("filter", "http://127.0.0.1:1")
				entry.AdmissionTopics = []string{"tm_bound"}
				require.NoError(t, reg.Add(entry))
				require.NoError(t, reg.Remove(entry.Name))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecar-state.json"), []byte("invalid"), 0600))
			} else {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecars.json"), []byte("invalid"), 0600))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "sidecar-decision-bindings.json"), []byte(tc.bad), 0600))
			}
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRejectedSidecarRegistryStartup$")
			cmd.Env = append(os.Environ(), dataDirEnv+"="+dir)
			output, err := cmd.CombinedOutput()
			if tc.bad == "" {
				require.NoError(t, err, "%s", output)
				require.Equal(t, 1, strings.Count(string(output), "level=WARN"), "%s", output)
				require.Contains(t, string(output), sidecar.StateDamaged)
				return
			}
			var exit *exec.ExitError
			require.ErrorAs(t, err, &exit, "%s", output)
			require.Equal(t, 1, exit.ExitCode())
			require.Contains(t, string(output), sidecar.ErrSavedDecisionBindings.Error())
		})
	}
}

func TestWireSidecarsStartsForwardingAfterOperatorCreatesRegistry(t *testing.T) {
	dir := t.TempDir()
	rt := &nodeRuntime{cfg: &config.Config{Node: config.NodeConfig{DataDir: dir}}}
	srv := api.NewServer(api.ServerConfig{})
	t.Cleanup(srv.Close)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/health" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		io.WriteString(w, "sidecar response")
	}))
	t.Cleanup(upstream.Close)
	public := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		srv.Handler().ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}
	paths := []string{"/sidecar/v1/events", "/svc/x/resource", "/"}
	before := make([]*httptest.ResponseRecorder, len(paths))
	for i, path := range paths {
		before[i] = public(path)
	}
	rt.prepareSidecars(srv)()
	for i, path := range paths {
		after := public(path)
		require.Equal(t, before[i].Code, after.Code, path)
		require.Equal(t, before[i].Header(), after.Header(), path)
		require.Equal(t, before[i].Body.String(), after.Body.String(), path)
	}
	t.Cleanup(rt.close)

	handler := srv.Handler()
	request := func() *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", "/svc/x/resource", nil))
		return w
	}
	if got := request().Code; got != http.StatusNotFound {
		t.Fatalf("empty registry status = %d", got)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatalf("empty registry created files: %v %v", files, err)
	}
	registry := fmt.Sprintf(`[{"name":"x","upstream":%q,"auth":"none"}]`, upstream.URL)
	if err := os.WriteFile(filepath.Join(dir, "sidecars.json"), []byte(registry), 0600); err != nil {
		t.Fatal(err)
	}
	require.Eventually(t, func() bool {
		w := request()
		return w.Code == http.StatusOK && w.Body.String() == "sidecar response"
	}, 5*time.Second, 20*time.Millisecond)
}
