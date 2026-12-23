package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/stretchr/testify/require"
)

const opsTestWebhook = "https://relay.test/hook/hook-token-sentinel"

var opsTestSecrets = []string{"hook-token-sentinel", "relay.test"}

func opsFixture(t *testing.T, ops string) (string, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "anvil.toml")
	base := fmt.Sprintf("[node]\nname = 'node-under-test'\ndata_dir = %q\n[api]\nauth_token = 'token'\n%s", dir, ops)
	require.NoError(t, os.WriteFile(path, []byte(base), 0600))
	cfg, err := config.Load(path)
	require.NoError(t, err)
	return path, cfg
}

func opsServer(t *testing.T, rt *nodeRuntime) *api.Server {
	t.Helper()
	admin := rt.adminConfig()
	admin.Restart = nil
	srv := api.NewServer(api.ServerConfig{AuthToken: rt.cfg.API.AuthToken, NodeName: rt.cfg.Node.Name,
		Admin: admin, Traffic: api.TrafficConfig{Registry: counters.NewRegistry()}})
	t.Cleanup(srv.Close)
	rt.srv = srv
	return srv
}

func doctorOpsRows(t *testing.T, srv *api.Server) map[string]map[string]any {
	t.Helper()
	res := restartSettingsRequest(srv, http.MethodGet, "/admin/doctor", "token", "")
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	for _, secret := range opsTestSecrets {
		require.NotContains(t, res.Body.String(), secret)
	}
	var body struct {
		Results []map[string]any `json:"results"`
	}
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &body))
	rows := map[string]map[string]any{}
	for _, row := range body.Results {
		if id, _ := row["id"].(string); strings.HasPrefix(id, "ops.") {
			rows[id] = row
		}
	}
	return rows
}

func TestOpsKeysAreSettableEverywhereRedactedAndNeedARestart(t *testing.T) {
	path, cfg := opsFixture(t, "")
	rt := &nodeRuntime{cfg: cfg, configPath: path}
	srv := opsServer(t, rt)
	assertRestartSettingsNode(t, srv, false)

	body, err := json.Marshal(map[string]any{"set": map[string]any{
		"ops.alert_webhook_url": opsTestWebhook,
	}})
	require.NoError(t, err)
	patch := restartSettingsRequest(srv, http.MethodPatch, "/admin/settings", "token", string(body))
	require.Equal(t, http.StatusOK, patch.Code, patch.Body.String())
	for _, secret := range opsTestSecrets {
		require.NotContains(t, patch.Body.String(), secret)
	}
	assertRestartSettingsNode(t, srv, false, "ops.alert_webhook_url")

	show := restartSettingsRequest(srv, http.MethodGet, "/admin/settings", "token", "")
	require.Equal(t, http.StatusOK, show.Code)
	for _, secret := range opsTestSecrets {
		require.NotContains(t, show.Body.String(), secret, "GET /admin/settings leaked a configured URL")
	}
	var entries []settings.Entry
	require.NoError(t, json.Unmarshal(show.Body.Bytes(), &entries))
	values := map[string]any{}
	for _, entry := range entries {
		values[entry.Key] = entry.Value
		// ops.root_observation is read by root at each observation run, not
		// by the daemon, so it needs no restart.
		if strings.HasPrefix(entry.Key, "ops.") && entry.Key != "ops.root_observation" {
			require.Equal(t, settings.AppliesRestart, entry.Applies, entry.Key)
		}
		if entry.Key == "ops.root_observation" {
			require.Equal(t, settings.AppliesNow, entry.Applies)
		}
	}
	require.Equal(t, true, values["ops.root_observation"])
	require.Equal(t, "<set>", values["ops.alert_webhook_url"])
	for key := range values {
		require.False(t, strings.HasPrefix(key, "ops.heartbeat"), "the removed %s is still a setting", key)
	}

	refused := restartSettingsRequest(srv, http.MethodPatch, "/admin/settings", "token",
		`{"set":{"ops.alert_webhook_url":"http://relay.test/hook/hook-token-sentinel"}}`)
	require.GreaterOrEqual(t, refused.Code, 400)
	for _, secret := range opsTestSecrets {
		require.NotContains(t, refused.Body.String(), secret)
	}
	require.Contains(t, refused.Body.String(), "settings change refused: ops.alert_webhook_url")

	// config set and unset, and install --set, use the same keys.
	store := settings.NewStore(path, config.Config{}, func(raw []byte) (any, error) { return config.Parse(raw) })
	answer, err := store.SetAssignment("ops.alert_webhook_url="+opsTestWebhook, settings.OverlayLayer)
	require.NoError(t, err)
	require.Equal(t, settings.AppliesRestart, answer.Applies)
	out := captureStdout(t, func() { cmdConfig([]string{"set", "-config", path, "ops.alert_webhook_url=" + opsTestWebhook}) })
	require.Contains(t, out, `"applies": "restart"`)
	for _, secret := range opsTestSecrets {
		require.NotContains(t, out, secret)
	}
	shown := captureStdout(t, func() { cmdConfig([]string{"show", "-config", path}) })
	for _, secret := range opsTestSecrets {
		require.NotContains(t, shown, secret)
	}
	_, err = store.Unset("ops.alert_webhook_url", settings.OverlayLayer)
	require.NoError(t, err)
	rendered, err := applyDeployAssignments("[node]\ndata_dir = '/var/lib/anvil'\n", []string{"ops.alert_webhook_url=" + opsTestWebhook})
	require.NoError(t, err)
	installed, err := config.Parse([]byte(rendered))
	require.NoError(t, err)
	require.Equal(t, opsTestWebhook, installed.Ops.AlertWebhookURL)
	_, err = applyDeployAssignments("[node]\ndata_dir = '/var/lib/anvil'\n", []string{"ops.alert_webhook_url=http://relay.test/x"})
	require.Error(t, err)
	_, err = applyDeployAssignments("[node]\ndata_dir = '/var/lib/anvil'\n", []string{"ops.heartbeat_url=" + opsTestWebhook})
	require.Error(t, err, "the heartbeat is monitor.ping_url, not an [ops] key")
}

func TestOpsRowsAreAbsentUnlessConfiguredAndNeverShowAURL(t *testing.T) {
	path, cfg := opsFixture(t, "")
	rt := &nodeRuntime{cfg: cfg, configPath: path}
	srv := opsServer(t, rt)
	require.Empty(t, doctorOpsRows(t, srv), "a node with no [ops] key must report exactly as before")
	rt.wireOps()
	require.Empty(t, rt.cleanups, "nothing starts while no [ops] URL is set")

	path, cfg = opsFixture(t, "[ops]\nalert_webhook_url = '"+opsTestWebhook+"'\n")
	rt = &nodeRuntime{cfg: cfg, configPath: path}
	srv = opsServer(t, rt)
	rows := doctorOpsRows(t, srv)
	require.Len(t, rows, 1)
	require.Equal(t, "ok", rows["ops.alert_webhook"]["status"])
	require.Equal(t, map[string]any{"state": "ok"}, rows["ops.alert_webhook"]["fields"])
}

type opsRecorder struct {
	mu       sync.Mutex
	requests []string
}

func (r *opsRecorder) RoundTrip(req *http.Request) (*http.Response, error) {
	body := ""
	if req.Body != nil {
		raw, _ := io.ReadAll(req.Body)
		body = string(raw)
	}
	r.mu.Lock()
	r.requests = append(r.requests, req.Method+" "+req.URL.String()+" "+body)
	r.mu.Unlock()
	return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(""))}, nil
}

func (r *opsRecorder) seen() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.requests...)
}

// The daemon wiring reads the real doctor collection of the running API
// server: with rows failing in this bare node, the webhook posts the failing
// rows, none of it naming a URL in the doctor answer.
func TestWireOpsRunsTheWebhookOnTheNodesOwnDoctorRows(t *testing.T) {
	recorder := &opsRecorder{}
	netguard.SetRoundTripperForTest(t, recorder)
	path, cfg := opsFixture(t, "[ops]\nalert_webhook_url = '"+opsTestWebhook+"'\n")
	rt := &nodeRuntime{cfg: cfg, configPath: path, opsTestEval: 20 * time.Millisecond}
	srv := opsServer(t, rt)
	rt.wireOps()
	defer rt.close()
	require.Eventually(t, func() bool {
		for _, request := range recorder.seen() {
			if strings.HasPrefix(request, "POST "+opsTestWebhook+` {"node":"node-under-test","row":`) {
				return true
			}
		}
		return false
	}, 10*time.Second, 10*time.Millisecond)
	rows := doctorOpsRows(t, srv)
	require.Len(t, rows, 1)
	require.Equal(t, "ok", rows["ops.alert_webhook"]["status"])
}

// The doctor boundary redacts any row that carries a configured secret, so
// the [ops] URL is registered with it.
func TestOpsURLsAreKnownDoctorSecrets(t *testing.T) {
	_, cfg := opsFixture(t, "[ops]\nalert_webhook_url = '"+opsTestWebhook+"'\n")
	require.Contains(t, doctorKnownSecrets(cfg), opsTestWebhook)
}
