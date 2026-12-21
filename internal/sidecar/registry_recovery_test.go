package sidecar

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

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
			credentials, before, err := r.secrets.readStamped()
			require.NoError(t, err)
			saved, ok := r.Get(worker.Name)
			require.True(t, ok)
			require.True(t, saved.credentialBound)
			require.NotEmpty(t, saved.edit)
			require.True(t, saved.instance != "" && credentials[worker.Name].Instance == saved.instance,
				"fixture needs a credential tagged with the registration instance")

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
				_, after, err := r.secrets.readStamped()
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

	require.NoError(t, os.Chmod(r.secrets.path, 0644))
	require.ErrorIs(t, r.Remove(a.Name), ErrRepairPending)
	require.NoError(t, os.Chmod(r.secrets.path, 0600))
	retired, err := r.secrets.readRetirements()
	require.NoError(t, err)
	require.True(t, len(retired) == 1 && retired[a.Name] == unknownRetiredKey,
		"Remove did not leave a wildcard retirement for A")
	diskA, ok := r.secrets.Secret(a.Name)
	require.True(t, ok && diskA == oldA, "Remove did not leave the retired key on disk")

	var pending keyIntent
	write := r.writeRegistry
	r.writeRegistry = func(data []byte, check func() error) error {
		if err := write(data, check); err != nil {
			return err
		}
		pending, err = readKeyIntent(r.path)
		return err
	}
	a.Upstream = "http://127.0.0.1:23456"
	require.NoError(t, r.Add(a))
	newA := reserveCredential(t, r, a)
	require.True(t, pending.Name == a.Name && pending.Secret == newA && newA != oldA,
		"Add did not install the new pending key")
	retirementPath := r.secrets.retirementsPath()
	require.NoFileExists(t, retirementPath)
	require.NoFileExists(t, keyIntentPath(r.path))

	// Restore the two records removed after the real credential write.
	require.NoError(t, withSidecarLock(t.Context(), r.path, true, func(bool) error {
		if err := writeJSON(keyIntentPath(r.path), pending); err != nil {
			return err
		}
		return writeJSON(retirementPath, retired)
	}))

	var diagnostics bytes.Buffer
	blocked := New(dir, slog.New(slog.NewTextHandler(&diagnostics, nil)))
	blocked.SetBindingCatalog(catalog)
	require.ErrorIs(t, blocked.Load(), errSecrets)
	require.True(t, bytes.Contains(diagnostics.Bytes(), []byte("ERR_SIDECAR_SECRETS")),
		"startup did not report unavailable side-car secrets")
	require.Len(t, blocked.List(), 2)
	for _, worker := range []Entry{a, b} {
		current, ok := blocked.Get(worker.Name)
		require.True(t, ok)
		blocked.services[worker.Name].status.Healthy = true
		request := httptest.NewRequest(http.MethodGet, "/svc/"+worker.Name+"/", nil)
		reservation, failure := blocked.Reserve(request, current)
		if reservation != nil {
			reservation.Release()
			t.Fatalf("%s reserved with secrets unavailable", worker.Name)
		}
		require.NotNil(t, failure)
		require.Equal(t, "ERR_SIDECAR_UNAVAILABLE", failure.Code)
	}

	// The startup probe has stopped. Apply only the operator's file deletion.
	require.NoError(t, os.Remove(retirementPath))
	for _, stage := range []string{"recovery startup", "second restart"} {
		t.Run(stage, func(t *testing.T) {
			restarted := New(dir, nil)
			restarted.SetBindingCatalog(catalog)
			require.NoError(t, restarted.Load())
			actualA := reserveCredential(t, restarted, a)
			require.True(t, actualA == newA && actualA != oldA, "A did not use the interrupted Add key")
			require.True(t, reserveCredential(t, restarted, b) == oldB, "B did not keep its original key")
			require.NoFileExists(t, keyIntentPath(r.path))
		})
	}
}
