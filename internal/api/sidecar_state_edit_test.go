package api

import (
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Change the persisted configuration without going through Set or changing
// the registration's instance, edit nonce, or credential.
func editSidecarStateFile(t *testing.T, dir, name, field, value string) {
	t.Helper()
	path := filepath.Join(dir, "sidecar-state.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	var wrapper struct {
		State  json.RawMessage   `json:"state"`
		Digest [sha256.Size]byte `json:"sha256"`
	}
	require.NoError(t, json.Unmarshal(data, &wrapper))
	var state map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(wrapper.State, &state))
	var entries []map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(state["registry"], &entries))
	found := false
	for i, entry := range entries {
		var entryName string
		require.NoError(t, json.Unmarshal(entry["name"], &entryName))
		if entryName != name {
			continue
		}
		found = true
		switch {
		case field == "":
			entries = append(entries[:i], entries[i+1:]...)
			var keys map[string]json.RawMessage
			require.NoError(t, json.Unmarshal(state["credentials"], &keys))
			delete(keys, name)
			state["credentials"], err = json.Marshal(keys)
			require.NoError(t, err)
		case value == "":
			delete(entry, field)
		default:
			entry[field] = json.RawMessage(value)
		}
		break
	}
	require.True(t, found)
	state["registry"], err = json.Marshal(entries)
	require.NoError(t, err)
	wrapper.State, err = json.Marshal(state)
	require.NoError(t, err)
	wrapper.Digest = sha256.Sum256(wrapper.State)
	data, err = json.Marshal(wrapper)
	require.NoError(t, err)
	staged := path + ".replacement"
	require.NoError(t, os.WriteFile(staged, data, 0600))
	require.NoError(t, os.Rename(staged, path))
}
