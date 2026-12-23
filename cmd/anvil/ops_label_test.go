package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/stretchr/testify/require"
)

const labelKey = "ops.alert_label"

func labelStore(t *testing.T) (*settings.Store, string) {
	t.Helper()
	store, base := operationalStore(t)
	return store.WithWriteCheck(settingsWriteCheck), base
}

// ops.alert_label is a plain, restart-applied setting on every settings surface;
// a value outside 1 to 64 printable ASCII characters is refused by each.
func TestAlertLabelIsSettableEverywhereAndRefusedWhenInvalid(t *testing.T) {
	bad := map[string]string{ // TOML literal -> what is wrong
		`"` + strings.Repeat("a", 65) + `"`: "65 characters", `"a\tb"`: "tab", `"a\u0001b"`: "control", `"serveur-é"`: "non-ASCII",
	}
	t.Run("config set", func(t *testing.T) {
		store, _ := labelStore(t)
		answer, err := store.SetAssignment(labelKey+`="server-7"`, settings.OverlayLayer)
		require.NoError(t, err)
		require.Equal(t, settings.AppliesRestart, answer.Applies)
		entry, err := store.Get(labelKey)
		require.NoError(t, err)
		require.Equal(t, "server-7", entry.Value, "a name is shown plain")
		for literal, why := range bad {
			_, err := store.SetAssignment(labelKey+"="+literal, settings.OverlayLayer)
			require.Error(t, err, why)
			require.Contains(t, err.Error(), labelKey)
		}
		_, err = store.SetAssignment(labelKey+`="  spaced name  "`, settings.OverlayLayer)
		require.NoError(t, err)
		_, err = store.Unset(labelKey, settings.OverlayLayer)
		require.NoError(t, err)
	})
	t.Run("install", func(t *testing.T) {
		_, base := labelStore(t)
		rendered, err := applyDeployAssignments(base, []string{labelKey + `="server-7"`})
		require.NoError(t, err)
		cfg, err := config.Parse([]byte(rendered))
		require.NoError(t, err)
		require.Equal(t, "server-7", cfg.Ops.AlertLabel)
		for literal, why := range bad {
			_, err := applyDeployAssignments(base, []string{labelKey + "=" + literal})
			require.ErrorIs(t, err, config.ErrAlertLabel, why)
		}
	})
	t.Run("admin patch", func(t *testing.T) {
		path, cfg := opsFixture(t, "")
		rt := &nodeRuntime{cfg: cfg, configPath: path}
		srv := opsServer(t, rt)
		assertRestartSettingsNode(t, srv, false)
		patch := restartSettingsRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"`+labelKey+`":"server-7"}}`)
		require.Equal(t, http.StatusOK, patch.Code, patch.Body.String())
		assertRestartSettingsNode(t, srv, false, labelKey)

		show := restartSettingsRequest(srv, http.MethodGet, "/admin/settings", "token", "")
		var entries []settings.Entry
		require.NoError(t, json.Unmarshal(show.Body.Bytes(), &entries))
		found := false
		for _, entry := range entries {
			if entry.Key == labelKey {
				found = true
				require.Equal(t, "server-7", entry.Value)
				require.Equal(t, settings.AppliesRestart, entry.Applies)
			}
		}
		require.True(t, found, "ops.alert_label is not on GET /admin/settings")

		for name, value := range map[string]string{
			"65 characters": `"` + strings.Repeat("a", 65) + `"`, "control character": `"a\u0007b"`, "tab": `"a\tb"`, "non-ASCII": `"serveur-é"`,
		} {
			refused := restartSettingsRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"`+labelKey+`":`+value+`}}`)
			require.Equal(t, http.StatusBadRequest, refused.Code, "%s: %s", name, refused.Body.String())
			require.Contains(t, refused.Body.String(), "settings change refused: "+labelKey, name)
		}
		unset := restartSettingsRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"unset":["`+labelKey+`"]}`)
		require.Equal(t, http.StatusOK, unset.Code, unset.Body.String())
		assertRestartSettingsNode(t, srv, false)
	})
}

func TestAlertLabelAppliesOnRestartAndRidesNoOtherSurface(t *testing.T) {
	require.Equal(t, settings.AppliesRestart, settings.Applies(labelKey))
	for _, key := range settings.KnownKeys(config.Config{}) {
		if key.Name == labelKey {
			require.False(t, key.Secret, "a label is a name, not a secret")
			return
		}
	}
	t.Fatal("ops.alert_label is not a known setting")
}

// The label value never reaches a public route's answer.
func TestAlertLabelNeverReachesAPublicRoute(t *testing.T) {
	wire := newAlertWire(t, alertWireConfig)
	paths := []string{"/", "/status", "/health", "/stats", "/getInfo", "/mesh/status", "/mesh/nodes", "/overlay/services",
		"/overlay/topics", "/.well-known/anvil", "/.well-known/x402", "/.well-known/x402-info", "/.well-known/identity",
		"/headers/tip", "/explorer", "/mempool/watch", "/wallet/summary", "/listTopicManagers", "/listLookupServiceProviders"}
	for _, path := range paths {
		request, _ := http.NewRequest(http.MethodGet, path, nil)
		recorder := servePublic(wire, request)
		require.NotContains(t, recorder, alertWireLabel, "GET %s showed the alert label", path)
		require.NotContains(t, recorder, "server-label", path)
	}
}

// servePublic answers one unauthenticated GET and returns everything it wrote.
// A route that needs a subsystem this bare node lacks may panic; it wrote
// nothing then, and the middleware's recovery is not what is under test.
func servePublic(wire *alertWire, request *http.Request) (out string) {
	response := httptest.NewRecorder()
	defer func() {
		_ = recover()
		out = response.Body.String() + fmt.Sprint(response.Header())
	}()
	wire.srv.Handler().ServeHTTP(response, request)
	return ""
}

// The heartbeat, run for real against a recorded client, carries no label.
func TestAlertLabelIsNotInTheHeartbeat(t *testing.T) {
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)
	seen := make(chan string, 16)
	_, cfg := opsFixture(t, "[ops]\nalert_label = '"+alertWireLabel+"'\n[monitor]\nping_url = 'https://monitor.test/ping'\nping_interval = '1m'\n")
	require.Equal(t, alertWireLabel, cfg.Ops.AlertLabel)
	rt := &nodeRuntime{cfg: cfg, goodNeighbour: goodneighbour.NewState(goodneighbour.Limits{}, nil),
		heartbeat: heartbeatDependencies{
			client: &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				seen <- request.Method + " " + request.URL.String() + " " + fmt.Sprint(request.Header)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody}, nil
			})},
			headersHealthy: func() bool { return true },
			freeBytes:      func(string) (uint64, bool) { return 1 << 40, true },
		}}
	rt.wireHeartbeat()
	defer rt.close()
	select {
	case request := <-seen:
		require.Contains(t, request, "GET https://monitor.test/ping")
		require.NotContains(t, strings.ToLower(request), "label")
		require.NotContains(t, request, "server-label")
	case <-time.After(5 * time.Second):
		t.Fatal("the heartbeat did not ping")
	}
}

// Only the config, the webhook notifier and its wiring may name the label: a
// source scan, so a new use (a gossip field, a SHIP advert, a log line) fails
// here and has to be decided on purpose.
func TestAlertLabelIsUsedOnlyWhereTheWebhookBodyIsBuilt(t *testing.T) {
	allowed := map[string]bool{
		"cmd/anvil/deploy_templates.go":     true, // refuses a bad value at install
		"cmd/anvil/settings_write_check.go": true, // refuses a bad value on config set
		"internal/api/admin_settings.go":    true, // refuses a bad value on PATCH
		"internal/api/admin_alert_probe.go": true, // names the key only, to refuse a test while it is pending a restart
		"cmd/anvil/ops_wire.go":             true, // hands the value to the notifier
		"internal/config/good_neighbour.go": true, // calls finalizeAlertLabel
		"internal/config/ops.go":            true, // the field
		"internal/config/ops_label.go":      true, // its validation
		"internal/opsalert/notifier.go":     true, // Config.Label
		"internal/opsalert/test_send.go":    true, // the test body
		"internal/opsalert/webhook.go":      true, // the real body
	}
	pattern := regexp.MustCompile(`(?i)alert_?label`)
	field := regexp.MustCompile(`\.Label\b`) // the notifier's own name for it
	var used []string
	root := filepath.Join("..", "..")
	require.NoError(t, filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() && (entry.Name() == ".git" || entry.Name() == ".codex-worktrees" || entry.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		rel = filepath.ToSlash(rel)
		notifierScope := strings.HasPrefix(rel, "internal/opsalert/") || rel == "cmd/anvil/ops_wire.go"
		if pattern.Match(raw) || (notifierScope && field.Match(raw)) {
			used = append(used, rel)
		}
		return nil
	}))
	sort.Strings(used)
	for _, file := range used {
		require.True(t, allowed[file], "%s names the alert label; it belongs only in the webhook body path", file)
	}
	require.Contains(t, used, "internal/config/ops_label.go", "the scan is not looking at the tree")
	require.Contains(t, used, "internal/opsalert/notifier.go", "the scan does not see the notifier's Label field")
	// and no log, print or error call in those files carries it, however many lines it spans
	for _, file := range used {
		raw, err := os.ReadFile(filepath.Join(root, file))
		require.NoError(t, err)
		violations, err := labelOutputCalls(file, raw)
		require.NoError(t, err)
		require.Empty(t, violations, "%s sends the label to a log, print or error call", file)
	}
}
