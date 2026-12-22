package sidecar

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

func writeTestStateEntries(t *testing.T, r *Registry, entries ...Entry) {
	t.Helper()
	editTestState(t, r, func(state *stateFile) {
		keys := make(map[string]credential, len(entries))
		for _, entry := range entries {
			key := state.Keys[entry.Name]
			if key.Key == "" {
				fresh, err := randomHex(32)
				require.NoError(t, err)
				key = credential{Key: fresh, Instance: entry.instance}
			}
			keys[entry.Name] = key
		}
		state.Entries, state.Keys = entries, keys
	})
}

func writeTestStateBytes(t *testing.T, r *Registry, data []byte) {
	t.Helper()
	require.NoError(t, withCheckedSidecarLock(t.Context(), r.path, true, func(check func() error) error {
		_, err := stateWriter(statePath(r.path), nil)(data, check)
		return err
	}))
}

func testStateBytes(t *testing.T, r *Registry) []byte {
	t.Helper()
	data, err := os.ReadFile(statePath(r.path))
	require.NoError(t, err)
	return data
}

func testStateWithEdit(t *testing.T, r *Registry, edit func(*stateFile)) []byte {
	t.Helper()
	state, _, err := readState(statePath(r.path))
	require.NoError(t, err)
	edit(&state)
	data, err := state.encode()
	require.NoError(t, err)
	return data
}

func seedLegacyCredential(t *testing.T, r *Registry, name string) string {
	t.Helper()
	key, err := randomHex(32)
	require.NoError(t, err)
	require.NoError(t, writeJSON(r.secrets.path, map[string]credential{name: {Key: key}}))
	return key
}

func testStatePayload(t *testing.T, data []byte) statePayload {
	t.Helper()
	var envelope stateEnvelope
	var payload statePayload
	require.NoError(t, json.Unmarshal(data, &envelope))
	require.NoError(t, json.Unmarshal(envelope.Payload, &payload))
	return payload
}

func encodeTestStatePayload(t *testing.T, payload statePayload) []byte {
	t.Helper()
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	encoded, err := json.Marshal(stateEnvelope{Payload: data, Digest: sha256.Sum256(data)})
	require.NoError(t, err)
	return encoded
}

func editTestState(t *testing.T, r *Registry, edit func(*stateFile)) {
	t.Helper()
	path := statePath(r.path)
	require.NoError(t, withCheckedSidecarLock(t.Context(), r.path, true, func(check func() error) error {
		state, stamp, err := readState(path)
		require.NoError(t, err)
		require.NotEqual(t, fileStamp{}, stamp)
		edit(&state)
		data, err := state.encode()
		require.NoError(t, err)
		_, err = stateWriter(path, nil)(data, checkStateVersion(path, stamp, check))
		return err
	}))
}

func editTestStateSameMetadata(t *testing.T, r *Registry, replace bool, edit func(*stateFile)) {
	t.Helper()
	path := statePath(r.path)
	require.NoError(t, withCheckedSidecarLock(t.Context(), r.path, true, func(check func() error) error {
		state, _, err := readState(path)
		require.NoError(t, err)
		before, err := os.Stat(path)
		require.NoError(t, err)
		edit(&state)
		data, err := state.encode()
		require.NoError(t, err)
		size := int(before.Size())
		require.LessOrEqual(t, len(data), size)
		dest := path
		if replace {
			dest += ".replacement"
		}
		require.NoError(t, os.WriteFile(dest, append(data, bytes.Repeat([]byte{' '}, size-len(data))...), 0600))
		require.NoError(t, os.Chtimes(dest, before.ModTime(), before.ModTime()))
		if replace {
			require.NoError(t, check())
			require.NoError(t, os.Rename(dest, path))
		}
		after, err := os.Stat(path)
		require.NoError(t, err)
		require.Equal(t, !replace, os.SameFile(before, after))
		require.Equal(t, before.ModTime(), after.ModTime())
		require.Equal(t, before.Size(), after.Size())
		return nil
	}))
}

func padTestState(t *testing.T, r *Registry) {
	t.Helper()
	// The JSON digest array's length varies with the number of digits in
	// each byte. Leave enough trailing whitespace to keep the edit's size.
	writeTestStateBytes(t, r, append(testStateBytes(t, r), bytes.Repeat([]byte{' '}, 128)...))
}
