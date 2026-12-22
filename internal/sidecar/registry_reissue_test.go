package sidecar

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUntaggedRegistrationReissuesRemovedWorkersCredential(t *testing.T) {
	for _, replace := range []bool{false, true} {
		name := "watcher"
		if replace {
			name = "Set"
		}
		t.Run(name, func(t *testing.T) {
			r := New(t.TempDir(), nil)
			entry := DefaultEntry("worker", exampleUpstream)
			require.NoError(t, r.Add(entry))
			removed, ok := r.secrets.Secret(entry.Name)
			require.True(t, ok)

			r = retireLegacyFixture(t, r, entry.Name, removed)
			keys, _, err := r.secrets.readLegacy()
			require.NoError(t, err)
			require.NotEmpty(t, keys[entry.Name].Instance)
			require.True(t, keys[entry.Name].Key == removed)

			entry.Upstream = "http://127.0.0.1:23456"
			require.NoError(t, withSidecarLock(t.Context(), r.path, true, func(bool) error {
				return writeEntries(r.path, []Entry{entry})
			}))
			if replace {
				require.NoError(t, r.Set(entry))
			} else {
				require.NoError(t, r.load(t.Context(), false))
			}
			requireReissuedReservation(t, r, entry, removed)
			require.NoError(t, r.load(t.Context(), false))
			require.Equal(t, "credential reissued", r.OperatorEntries()[0].CredentialStatus)
		})
	}
}

func TestLegacySetReportsCredentialReissueAfterMissingFile(t *testing.T) {
	r := New(t.TempDir(), nil)
	entry := DefaultEntry("worker", exampleUpstream)
	require.NoError(t, writeEntries(r.path, []Entry{entry}))
	require.NoError(t, r.Load())
	old, ok := r.secrets.Secret(entry.Name)
	require.True(t, ok)
	require.Empty(t, r.OperatorEntries()[0].CredentialStatus)
	provisioned, ok := r.Get(entry.Name)
	require.True(t, ok)
	r = New(t.TempDir(), nil)
	var err error
	provisioned.edit, err = randomHex(16)
	require.NoError(t, err)
	require.NoError(t, writeEntries(r.path, []Entry{provisioned}))
	require.NoFileExists(t, r.secrets.path)

	entry.Description = "updated"
	require.NoError(t, r.Set(entry))
	requireReissuedReservation(t, r, entry, old)
}

func TestRetiredCredentialReissuedAcrossRegistrations(t *testing.T) {
	for _, load := range []string{"watcher", "restart"} {
		t.Run(load, func(t *testing.T) {
			dir := t.TempDir()
			r := New(dir, nil)
			entry := DefaultEntry("worker", exampleUpstream)
			require.NoError(t, r.Add(entry))
			first := reserveCredential(t, r, entry)
			r = retireLegacyFixture(t, r, entry.Name, first)
			dir = filepath.Dir(r.path)

			entry.Upstream = "http://127.0.0.1:23456"
			writeHandEditedEntries(t, r, entry)
			if load == "restart" {
				r = New(dir, nil)
				require.NoError(t, r.Load())
			} else {
				require.NoError(t, r.load(t.Context(), false))
			}
			second := requireReissuedReservation(t, r, entry, first)
			require.NoFileExists(t, r.secrets.retirementsPath())
			r = retireLegacyFixture(t, r, entry.Name, second)
			dir = filepath.Dir(r.path)

			entry.Upstream = "http://127.0.0.1:23457"
			writeHandEditedEntries(t, r, entry)
			_, err := LocalSecret(dir, entry.Name, false)
			require.ErrorIs(t, err, errSecrets)
			require.NoError(t, r.Set(entry))
			third := requireReissuedReservation(t, r, entry, second)
			require.True(t, third != first, "reservation reused the first worker's credential")
			require.NoFileExists(t, r.secrets.retirementsPath())
		})
	}
}

func TestRetiredCredentialReissuedAfterBookkeepingRemoved(t *testing.T) {
	r := New(t.TempDir(), nil)
	entry := DefaultEntry("worker", exampleUpstream)
	require.NoError(t, r.Add(entry))
	original := reserveCredential(t, r, entry)

	keys, err := r.secrets.read()
	require.NoError(t, err)
	r = New(t.TempDir(), nil)
	require.NoError(t, writeJSON(r.secrets.path, keys))
	writeHandEditedEntries(t, r, entry)
	require.NoError(t, r.load(t.Context(), false))
	old := requireReissuedReservation(t, r, entry, original)
	r = retireLegacyFixture(t, r, entry.Name, old)
	entry.Upstream = "http://127.0.0.1:23456"
	writeHandEditedEntries(t, r, entry)
	require.NoError(t, r.Set(entry))
	requireReissuedReservation(t, r, entry, old)
	require.NoFileExists(t, r.secrets.retirementsPath())
}

func TestRetiredCredentialReissuedEvenWithMatchingInstance(t *testing.T) {
	r := New(t.TempDir(), nil)
	entry := DefaultEntry("worker", exampleUpstream)
	require.NoError(t, r.Add(entry))
	entry, _ = r.Get(entry.Name)
	old := reserveCredential(t, r, entry)
	r = retireLegacyFixture(t, r, entry.Name, old)
	entry.Upstream = "http://127.0.0.1:23456"
	writeHandEditedEntries(t, r, entry)
	require.NoError(t, r.load(t.Context(), false))
	requireReissuedReservation(t, r, entry, old)
}

// The unified Remove prunes the key in the same commit. A stale credential
// paired with a retirement can arrive only in an imported split snapshot.
func retireLegacyFixture(t *testing.T, r *Registry, name, key string) *Registry {
	t.Helper()
	keys, err := r.secrets.read()
	require.NoError(t, err)
	require.True(t, keys[name].Key == key)
	require.NoError(t, r.Remove(name))
	require.Empty(t, r.List())
	_, ok := r.secrets.Secret(name)
	require.False(t, ok)

	legacy := New(t.TempDir(), nil)
	require.NoError(t, writeJSON(legacy.secrets.path, keys))
	require.NoError(t, writeJSON(legacy.secrets.retirementsPath(), retiredKeys{name: keyDigest(key)}))
	return legacy
}

func writeHandEditedEntries(t *testing.T, r *Registry, entries ...Entry) {
	t.Helper()
	require.NoError(t, withSidecarLock(t.Context(), r.path, true, func(bool) error {
		return writeEntries(r.path, entries)
	}))
}

func requireReissuedReservation(t *testing.T, r *Registry, entry Entry, previous string) string {
	t.Helper()
	key := reserveCredential(t, r, entry)
	require.True(t, key != previous, "reservation reused the prior credential")
	rows := r.OperatorEntries()
	require.Len(t, rows, 1)
	require.Equal(t, "credential reissued", rows[0].CredentialStatus)
	return key
}

func reserveCredential(t *testing.T, r *Registry, entry Entry) string {
	t.Helper()
	current, ok := r.Get(entry.Name)
	require.True(t, ok)
	require.Equal(t, entry.Upstream, current.Upstream)
	r.services[entry.Name].status.Healthy = true
	request := httptest.NewRequest(http.MethodGet, "/svc/"+entry.Name+"/", nil)
	reservation, failure := r.Reserve(request, current)
	require.Nil(t, failure)
	require.NotNil(t, reservation)
	defer reservation.Release()
	saved, ok := r.secrets.Secret(entry.Name)
	require.True(t, ok && saved == reservation.secret, "reservation did not capture the saved credential")
	return reservation.secret
}
