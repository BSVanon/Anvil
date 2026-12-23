package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/config/settings"
	"github.com/stretchr/testify/require"
)

// ops.root_observation is an ordinary [ops] key: default true, listed by
// GET /admin/settings, set by PATCH, config set|unset and install --set, and
// applying now because root reads it at each observation run.
func TestRootObservationKnobIsSettableEverywhere(t *testing.T) {
	defaults, err := config.Parse(nil)
	require.NoError(t, err)
	require.True(t, defaults.Ops.RootObservation)
	require.Equal(t, settings.AppliesNow, settings.Applies("ops.root_observation"))

	path, cfg := opsFixture(t, "")
	rt := &nodeRuntime{cfg: cfg, configPath: path}
	srv := opsServer(t, rt)
	entry := settingsEntry(t, srv, "ops.root_observation")
	require.Equal(t, true, entry.Value)
	require.Equal(t, settings.SourceDefault, entry.Source)
	require.Equal(t, settings.AppliesNow, entry.Applies)

	patch := restartSettingsRequest(srv, http.MethodPatch, "/admin/settings", "token", `{"set":{"ops.root_observation":false}}`)
	require.Equal(t, http.StatusOK, patch.Code, patch.Body.String())
	require.Contains(t, patch.Body.String(), `"applies":"now"`)
	loaded, err := config.Load(path)
	require.NoError(t, err)
	require.False(t, loaded.Ops.RootObservation)
	entry = settingsEntry(t, srv, "ops.root_observation")
	require.Equal(t, false, entry.Value)
	require.Equal(t, settings.SourceOverlay, entry.Source)
	assertRestartSettingsNode(t, srv, false)

	out := captureStdout(t, func() { cmdConfig([]string{"unset", "-config", path, "ops.root_observation"}) })
	require.Contains(t, out, `"applies": "now"`)
	loaded, err = config.Load(path)
	require.NoError(t, err)
	require.True(t, loaded.Ops.RootObservation)
	out = captureStdout(t, func() { cmdConfig([]string{"set", "-config", path, "ops.root_observation=false"}) })
	require.Contains(t, out, `"applies": "now"`)
	loaded, err = config.Load(path)
	require.NoError(t, err)
	require.False(t, loaded.Ops.RootObservation)

	rendered, err := applyDeployAssignments("[node]\ndata_dir = '/var/lib/anvil'\n", []string{"ops.root_observation=false"})
	require.NoError(t, err)
	installed, err := config.Parse([]byte(rendered))
	require.NoError(t, err)
	require.False(t, installed.Ops.RootObservation)
}

func settingsEntry(t *testing.T, srv *api.Server, key string) settings.Entry {
	t.Helper()
	show := restartSettingsRequest(srv, http.MethodGet, "/admin/settings", "token", "")
	require.Equal(t, http.StatusOK, show.Code)
	var entries []settings.Entry
	require.NoError(t, json.Unmarshal(show.Body.Bytes(), &entries))
	for _, entry := range entries {
		if entry.Key == key {
			return entry
		}
	}
	t.Fatalf("%s is not listed: %s", key, strings.TrimSpace(show.Body.String())[:80])
	return settings.Entry{}
}
