package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/stretchr/testify/require"
)

const restartHourKey = "node.settings_restart_hour"

func restartHourEntry(t *testing.T, path string) settings.Entry {
	t.Helper()
	var entries []settings.Entry
	require.NoError(t, json.Unmarshal([]byte(captureStdout(t, func() {
		cmdConfig([]string{"show", "-config", path})
	})), &entries))
	for _, entry := range entries {
		if entry.Key == restartHourKey {
			return entry
		}
	}
	t.Fatalf("%s is not listed by config show", restartHourKey)
	return settings.Entry{}
}

func TestSettingsRestartHourIsAnOrdinaryLiveKey(t *testing.T) {
	path := configCLIBase(t, "")
	entry := restartHourEntry(t, path)
	require.Nil(t, entry.Value, "unset must read as null, never 0 (0 is midnight UTC)")
	require.Equal(t, settings.SourceDefault, entry.Source)
	require.Equal(t, settings.AppliesNow, entry.Applies)

	out := captureStdout(t, func() { cmdConfig([]string{"set", "-config", path, restartHourKey + "=0"}) })
	require.Contains(t, out, `"applies": "now"`)
	entry = restartHourEntry(t, path)
	require.EqualValues(t, 0, entry.Value)
	require.Equal(t, settings.SourceOverlay, entry.Source)

	captureStdout(t, func() { cmdConfig([]string{"set", "-config", path, restartHourKey + "=23"}) })
	require.EqualValues(t, 23, restartHourEntry(t, path).Value)

	captureStdout(t, func() { cmdConfig([]string{"unset", "-config", path, restartHourKey}) })
	entry = restartHourEntry(t, path)
	require.Nil(t, entry.Value)
	require.Equal(t, settings.SourceDefault, entry.Source)
}

func TestSettingsRestartHourStoreRefusesOutOfRange(t *testing.T) {
	path := configCLIBase(t, "")
	store := settings.NewStore(path, config.Config{}, func(data []byte) (any, error) { return config.Parse(data) })
	for _, value := range []string{"24", "-1", "99", "1.5", `"3"`} {
		_, err := store.Set(restartHourKey, value, settings.OverlayLayer)
		require.Error(t, err, value)
		entry, getErr := store.Get(restartHourKey)
		require.NoError(t, getErr)
		require.Nil(t, entry.Value, "a refused value %s must not be saved", value)
	}
	_, err := store.Set(restartHourKey, "24", settings.OverlayLayer)
	require.ErrorContains(t, err, config.ErrSettingsRestartHour.Error())
}

func TestSettingsRestartHourInstallSetRefusesOutOfRange(t *testing.T) {
	rendered := renderConfig("a", t.TempDir(), "", "node", "https://node.example.invalid", t.TempDir())
	got, err := applyDeployAssignments(rendered, []string{restartHourKey + "=4"})
	require.NoError(t, err)
	cfg, err := config.Parse([]byte(got))
	require.NoError(t, err)
	require.NotNil(t, cfg.Node.SettingsRestartHour)
	require.Equal(t, 4, *cfg.Node.SettingsRestartHour)
	_, err = applyDeployAssignments(rendered, []string{restartHourKey + "=24"})
	require.Error(t, err)
}

func TestSettingsRestartHourViaAdminAPIAndNeverRestartNeeded(t *testing.T) {
	path := restartSettingsFixture(t)
	srv := bootRestartSettingsFixture(t, path)

	res := restartSettingsRequest(srv, http.MethodGet, "/admin/settings", "token", "")
	require.Equal(t, http.StatusOK, res.Code)
	var entries []settings.Entry
	require.NoError(t, json.Unmarshal(res.Body.Bytes(), &entries))
	var found bool
	for _, entry := range entries {
		if entry.Key == restartHourKey {
			found = true
			require.Nil(t, entry.Value)
			require.Equal(t, settings.SourceDefault, entry.Source)
			require.Equal(t, settings.AppliesNow, entry.Applies)
		}
	}
	require.True(t, found, "key missing from GET /admin/settings")

	res = restartSettingsRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"`+restartHourKey+`":3}}`)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.Contains(t, res.Body.String(), `"applies":"now"`)
	assertRestartSettingsNode(t, srv, false) // an applies-now key never waits for a restart

	res = restartSettingsRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"`+restartHourKey+`":24}}`)
	require.Equal(t, http.StatusBadRequest, res.Code)
	require.False(t, strings.Contains(res.Body.String(), "24"), "the refusal is fixed text: %s", res.Body.String())

	patchRestartSettings(t, srv, `{"set":{"content.serve":"all"}}`)
	assertRestartSettingsNode(t, srv, false, "content.serve") // only the restart-applied key waits

	res = restartSettingsRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"unset":["`+restartHourKey+`"]}`)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
}
