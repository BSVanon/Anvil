package sidecar

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/stretchr/testify/require"
)

func TestRegistryBookkeepingFieldRemoval(t *testing.T) {
	tests := []struct {
		name   string
		remove []string
		want   string
	}{
		{"edit only", []string{"edit"}, "kept"},
		{"credential_bound only", []string{"credential_bound"}, "kept"},
		{"edit and credential_bound", []string{"edit", "credential_bound"}, "kept"},
		{"instance only", []string{"instance"}, "refused"},
		{"instance and edit", []string{"instance", "edit"}, "refused"},
		{"instance and credential_bound", []string{"instance", "credential_bound"}, "reissued"},
		{"all three fields", []string{"instance", "credential_bound", "edit"}, "reissued"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := New(t.TempDir(), nil)
			worker := DefaultEntry("worker", exampleUpstream)
			require.NoError(t, r.Add(worker))
			worker.Description = "updated"
			require.NoError(t, r.Set(worker))
			original := reserveCredential(t, r, worker)
			credentials, _, err := r.secrets.readStamped()
			require.NoError(t, err)
			saved, ok := r.Get(worker.Name)
			require.True(t, ok)
			require.True(t, saved.credentialBound)
			require.NotEmpty(t, saved.edit)
			require.True(t, saved.instance != "" && credentials[worker.Name].Instance == saved.instance,
				"fixture needs a credential tagged with the registration instance")

			// The split-format edit and credential repair occur during upgrade.
			r = New(t.TempDir(), nil)
			require.NoError(t, writeEntries(r.path, []Entry{saved}))
			require.NoError(t, writeJSON(r.secrets.path, credentials))
			_, before, err := r.secrets.readLegacy()
			require.NoError(t, err)

			var edited registryEntry
			require.NoError(t, withSidecarLock(t.Context(), r.path, true, func(bool) error {
				var rows []map[string]json.RawMessage
				_, err := readJSON(r.path, &rows, false)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				for _, field := range tt.remove {
					_, present := rows[0][field]
					require.True(t, present, "fixture is missing %s", field)
					delete(rows[0], field)
				}
				data, err := json.Marshal(rows[0])
				require.NoError(t, err)
				require.NoError(t, json.Unmarshal(data, &edited))
				return writeJSON(r.path, rows)
			}))

			err = r.load(t.Context(), false)
			switch tt.want {
			case "kept":
				require.NoError(t, err)
				require.True(t, reserveCredential(t, r, worker) == original, "reservation used a different key")
			case "refused":
				require.ErrorIs(t, err, errRegistry)
				require.EqualError(t, edited.entry().validate(), "invalid sidecar instance")
				require.Empty(t, r.List())
				_, after, err := r.secrets.readLegacy()
				require.NoError(t, err)
				require.True(t, before.digest == after.digest, "rejected edit changed credentials on disk")
			case "reissued":
				require.NoError(t, err)
				requireReissuedReservation(t, r, worker, original)
			}
		})
	}
}

func TestInterruptedAddAfterUnreadableRemoveRecovery(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	catalog := BindingCatalog{AdmissionTopics: map[string]bool{"tm_worker": true}}
	r.SetBindingCatalog(catalog)
	a := DefaultEntry("worker-a", exampleUpstream)
	b := DefaultEntry("worker-b", exampleUpstream)
	// A bound topic keeps both registrations visible when startup pauses them.
	b.AdmissionTopics = []string{"tm_worker"}
	require.NoError(t, r.Add(a))
	require.NoError(t, r.Add(b))
	oldA := reserveCredential(t, r, a)
	oldB := reserveCredential(t, r, b)

	path := statePath(r.path)
	require.NoError(t, os.Chmod(path, 0644))
	require.ErrorIs(t, r.Remove(a.Name), stateError(StateUnreadable))
	require.NoError(t, os.Chmod(path, 0600))
	require.NoError(t, r.Load())
	require.True(t, reserveCredential(t, r, a) == oldA)
	require.NoError(t, r.Remove(a.Name))
	_, ok := r.secrets.Secret(a.Name)
	require.False(t, ok, "committed Remove left the retired key on disk")

	r.writeRegistry = stateWriter(path, func(step sitesfile.AtomicWriteStep) error {
		if step == sitesfile.AtomicWriteDirSync {
			return errors.New("directory sync interrupted")
		}
		return nil
	})
	a.Upstream = "http://127.0.0.1:23456"
	require.ErrorIs(t, r.Add(a), ErrRepairPending)
	committed, _, err := readState(path)
	require.NoError(t, err)
	newA := committed.Keys[a.Name].Key
	require.True(t, newA != "" && newA != oldA, "interrupted Add did not install the new key")
	require.True(t, committed.Keys[b.Name].Key == oldB)
	require.NoFileExists(t, r.secrets.retirementsPath())
	require.NoFileExists(t, keyIntentPath(r.path))

	require.NoError(t, os.Chmod(path, 0644))

	var diagnostics bytes.Buffer
	blocked := New(dir, slog.New(slog.NewTextHandler(&diagnostics, nil)))
	blocked.SetBindingCatalog(catalog)
	require.ErrorIs(t, blocked.Load(), stateError(StateUnreadable))
	require.True(t, bytes.Contains(diagnostics.Bytes(), []byte(StateUnreadable)),
		"startup did not report unavailable side-car secrets")
	require.Empty(t, blocked.List())
	for _, worker := range []Entry{a, b} {
		current, ok := committed.entry(worker.Name)
		require.True(t, ok)
		request := httptest.NewRequest(http.MethodGet, "/svc/"+worker.Name+"/", nil)
		reservation, failure := blocked.Reserve(request, current)
		if reservation != nil {
			reservation.Release()
			t.Fatalf("%s reserved with secrets unavailable", worker.Name)
		}
		require.NotNil(t, failure)
		require.Equal(t, "ERR_SIDECAR_UNAVAILABLE", failure.Code)
	}

	// Restore access to the committed snapshot without rewriting it.
	require.NoError(t, os.Chmod(path, 0600))
	for _, stage := range []string{"recovery startup", "second restart"} {
		t.Run(stage, func(t *testing.T) {
			restarted := New(dir, nil)
			restarted.SetBindingCatalog(catalog)
			require.NoError(t, restarted.Load())
			actualA := reserveCredential(t, restarted, a)
			require.True(t, actualA == newA && actualA != oldA, "A did not use the interrupted Add key")
			require.True(t, reserveCredential(t, restarted, b) == oldB, "B did not keep its original key")
			require.NoFileExists(t, filepath.Join(dir, "sidecars.json.pending-key"))
		})
	}
}
