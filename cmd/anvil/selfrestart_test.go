package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/config"
	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/stretchr/testify/require"
)

func TestInfoShowsRestartScheduledAtOnlyWhileDue(t *testing.T) {
	run := func(body string) (map[string]json.RawMessage, string) {
		netguard.SetRoundTripperForTest(t, upgradeRoundTripFunc(func(request *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		}))
		cfg := &config.Config{Node: config.NodeConfig{APIListen: ":9333"}, API: config.APIConfig{AuthToken: "token"}}
		snapshot := runtimeNodeInfo(cfg)
		require.NotNil(t, snapshot)
		var out bytes.Buffer
		writeInfoWithRuntime(&out, "identity", "address", "token", true, false, snapshot.WithheldSends, snapshot)
		var node map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(out.Bytes(), &node))
		out.Reset()
		writeInfoWithRuntime(&out, "identity", "address", "token", false, false, snapshot.WithheldSends, snapshot)
		return node, out.String()
	}

	node, text := run(`{"restart_needed_keys":["content.serve"],"restart_scheduled_at":"2026-12-23T03:00:00Z"}`)
	require.JSONEq(t, `"2026-12-23T03:00:00Z"`, string(node["restart_scheduled_at"]))
	require.Contains(t, text, "The node restarts itself to apply them at: 2026-12-23T03:00:00Z\n")

	node, text = run(`{"restart_needed_keys":["content.serve"]}`)
	require.NotContains(t, node, "restart_scheduled_at")
	require.NotContains(t, text, "restarts itself")

	node, text = run(`{}`)
	require.NotContains(t, node, "restart_scheduled_at")
	require.NotContains(t, text, "restarts itself")
}

func TestAdminNodeReportsRestartScheduledAtFromTheBootHour(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "anvil.toml")
	base := fmt.Sprintf("[node]\ndata_dir = %q\nsettings_restart_hour = 5\n[api]\nauth_token = 'token'\n[content]\nserve = 'off'\n", dir)
	require.NoError(t, os.WriteFile(path, []byte(base), 0600))
	srv := bootRestartSettingsFixture(t, path)

	node := func() map[string]json.RawMessage {
		res := restartSettingsRequest(srv, http.MethodGet, "/admin/node", "token", "")
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		var out map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(res.Body.Bytes(), &out))
		return out
	}
	require.NotContains(t, node(), "restart_scheduled_at", "nothing waits for a restart")

	patchRestartSettings(t, srv, `{"set":{"content.serve":"all"}}`)
	got := node()
	require.Contains(t, got, "restart_needed_keys")
	var due string
	require.NoError(t, json.Unmarshal(got["restart_scheduled_at"], &due))
	at, err := time.Parse(time.RFC3339, due)
	require.NoError(t, err)
	require.Equal(t, 5, at.UTC().Hour())
	require.Zero(t, at.UTC().Minute())

	// The hour applies live: the next answer already uses the new one.
	patchRestartSettings(t, srv, `{"set":{"node.settings_restart_hour":7}}`)
	require.NoError(t, json.Unmarshal(node()["restart_scheduled_at"], &due))
	at, err = time.Parse(time.RFC3339, due)
	require.NoError(t, err)
	require.Equal(t, 7, at.UTC().Hour())
	assertRestartSettingsNode(t, srv, false, "content.serve") // the hour itself never waits for a restart
}

func TestDoctorPrintsWhenTheSelfRestartIsDue(t *testing.T) {
	row := doctor.Result{ID: doctor.RestartScheduledID, Status: doctor.StatusOK,
		Fields: map[string]any{"due_at": "2026-12-23T03:00:00Z"}}
	out := captureStdout(t, func() { printRestartScheduledDoctor([]doctor.Result{row}) })
	require.Contains(t, out, "the node restarts itself at 2026-12-23T03:00:00Z (node.settings_restart_hour)")
	require.Empty(t, captureStdout(t, func() { printRestartScheduledDoctor(nil) }))
}

func TestUpgradeLockHeldSeesAnFlockAndNeverTakesIt(t *testing.T) {
	if _, err := os.Stat("/proc/locks"); err != nil {
		t.Skip("no kernel lock table")
	}
	path := filepath.Join(t.TempDir(), "anvil_upgrade.lock")
	require.False(t, upgradeLockHeld(path, "/proc/locks"), "no lock file means no upgrade")

	unlock, acquired, err := acquireUpgradeLock(path)
	require.NoError(t, err)
	require.True(t, acquired)
	require.True(t, upgradeLockHeld(path, "/proc/locks"), "a held upgrade lock must read as in progress")
	// The check must not have disturbed the holder: no one else can take it.
	_, again, err := acquireUpgradeLock(path)
	require.NoError(t, err)
	require.False(t, again)

	unlock()
	require.False(t, upgradeLockHeld(path, "/proc/locks"), "a released lock file is not an upgrade")
	free, ok, err := acquireUpgradeLock(path)
	require.NoError(t, err)
	require.True(t, ok, "the check left the lock free")
	free()
}

func TestUpgradeLockHeldFailsClosedWhenItCannotTell(t *testing.T) {
	if _, err := os.Stat("/proc/locks"); err != nil {
		t.Skip("no kernel lock table")
	}
	path := filepath.Join(t.TempDir(), "lock")
	require.NoError(t, os.WriteFile(path, nil, 0600))
	require.True(t, upgradeLockHeld(path, filepath.Join(t.TempDir(), "no-such-table")))
}
