package sidecar

import (
	"context"
	"crypto/sha256"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/BSVanon/Anvil/internal/sitesfile"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

func TestRegistryMutationDetectsHandEditBeforeRename(t *testing.T) {
	r := New(t.TempDir(), nil)
	require.NoError(t, r.Add(DefaultEntry("original", exampleUpstream)))
	entries, stamp, err := r.read()
	require.NoError(t, err)
	entries[0].Description = "requested change"
	data, err := encodeEntries(entries)
	require.NoError(t, err)
	entries[0].Description = "hand edit"
	require.NoError(t, writeEntries(r.path, entries))
	require.ErrorIs(t, r.commitMutation(t.Context(), stamp, data, nil, ""), ErrRegistryConflict)
	loaded, _ := r.Get("original")
	require.Equal(t, "hand edit", loaded.Description)
	entries, _, err = r.read()
	require.NoError(t, err)
	require.Equal(t, "hand edit", entries[0].Description)
}

func TestRegistryWatcherRetiresIdenticalExternalReregistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		r := New(dir, nil)
		e := DefaultEntry("replace", exampleUpstream)
		require.NoError(t, r.Add(e))
		before := r.services[e.Name]
		beforeKey, ok := r.secrets.Secret(e.Name)
		require.True(t, ok)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go r.Run(ctx)
		synctest.Wait()
		external := New(dir, nil)
		require.NoError(t, external.Remove(e.Name))
		require.NoError(t, external.Add(e))
		require.False(t, r.revisionCurrent(before.entry))
		time.Sleep(time.Second)
		synctest.Wait()
		r.mu.RLock()
		after := r.services[e.Name]
		r.mu.RUnlock()
		require.NotEqual(t, before.entry.instance, after.entry.instance)
		require.Error(t, before.generation.Err())
		afterKey, ok := r.secrets.Secret(e.Name)
		require.True(t, ok)
		require.True(t, afterKey != beforeKey, "key generation was reused")
	})
}

func TestReservationCapturesKeyAtSlotAdmission(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	e := DefaultEntry("slot", exampleUpstream)
	e.MaxConcurrent = 1
	require.NoError(t, r.Add(e))
	svc := r.services[e.Name]
	svc.status.Healthy = true
	req := httptest.NewRequest(http.MethodGet, "/svc/slot/", nil)
	first, fail := r.Reserve(req, svc.entry)
	require.Nil(t, fail)
	_, fail = r.Reserve(req, svc.entry)
	require.Equal(t, "ERR_SIDECAR_BUSY", fail.Code)
	first.Release()

	type admission struct {
		reservation *Reservation
		failure     *Failure
	}
	var second admission
	admitted := make(chan admission, 1)
	func() {
		// A pre-existing file-only registration may have its registry and
		// key on disk before advisory lock files have been created.
		require.NoError(t, os.Remove(r.path+".lock"))
		require.NoError(t, os.Remove(r.secrets.path+".lock"))
		r.mu.Lock()
		defer r.mu.Unlock()
		go func() {
			res, failure := r.Reserve(req, svc.entry)
			admitted <- admission{res, failure}
		}()
		// While the slot is inaccessible, the reservation must already
		// exclude a concurrent key rotation through the shared writer lock.
		require.Eventually(t, func() bool {
			lock, err := os.Open(r.secrets.path + ".lock")
			if err != nil {
				return false
			}
			defer lock.Close()
			err = unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB)
			if err == nil {
				_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
			}
			return errors.Is(err, unix.EWOULDBLOCK)
		}, time.Second, time.Millisecond)
	}()
	rotated, err := LocalSecret(dir, e.Name, true)
	require.NoError(t, err)
	select {
	case second = <-admitted:
	case <-time.After(time.Second):
		t.Fatal("reservation did not acquire its slot")
	}
	require.Nil(t, second.failure)
	require.Same(t, svc, second.reservation.service)
	require.True(t, second.reservation.secret == first.secret, "rotation ran ahead of slot admission")
	second.reservation.Release()

	third, fail := r.Reserve(req, svc.entry)
	require.Nil(t, fail)
	defer third.Release()
	require.True(t, third.secret == rotated && third.secret != first.secret, "rotation was not visible to the next reservation")
}

func TestLoadPrunesOrphanKeyWithMissingRegistry(t *testing.T) {
	dir := t.TempDir()
	_, err := NewSecrets(dir).Ensure("orphan")
	require.NoError(t, err)
	r := New(dir, nil)
	require.NoError(t, r.Load())
	require.NoFileExists(t, filepath.Join(dir, "sidecars.json"))
	_, ok := NewSecrets(dir).Secret("orphan")
	require.False(t, ok)
}

func TestRegistryMutationDetectsHandEditAfterRename(t *testing.T) {
	r := New(t.TempDir(), nil)
	require.NoError(t, r.Add(DefaultEntry("original", exampleUpstream)))
	entries, original, err := r.read()
	require.NoError(t, err)
	entries[0].Description = "requested change"
	data, err := encodeEntries(entries)
	require.NoError(t, err)
	require.NoError(t, writeSidecarJSON(r.path, data))
	require.NoError(t, writeEntries(r.path, []Entry{DefaultEntry("replacement", exampleUpstream)}))
	require.ErrorIs(t, r.finishMutation(t.Context(), original, sha256.Sum256(data), nil, nil), ErrRegistryConflict)
	require.Len(t, r.List(), 1)
	require.Equal(t, "replacement", r.List()[0].Name)
	_, old := r.secrets.Secret("original")
	_, active := r.secrets.Secret("replacement")
	require.False(t, old)
	require.True(t, active)
}

func TestRegistryWriteRejectionKeepsCredentials(t *testing.T) {
	r := New(t.TempDir(), nil)
	entry := DefaultEntry("original", exampleUpstream)
	require.NoError(t, r.Add(entry))
	_, original, err := r.read()
	require.NoError(t, err)
	orphan, err := r.secrets.Ensure("new")
	require.NoError(t, err)
	instance, err := randomHex(16)
	require.NoError(t, err)
	fresh, err := randomHex(32)
	require.NoError(t, err)
	require.NoError(t, writeJSON(keyIntentPath(r.path), keyIntent{Name: "new", Instance: instance, Secret: fresh}))
	require.ErrorIs(t, r.finishMutation(t.Context(), original, sha256.Sum256([]byte("staged snapshot")), &keyIntent{}, errors.New("registry rename failed")), errSidecarFile)
	require.NoFileExists(t, keyIntentPath(r.path))
	_, actual, err := r.read()
	require.NoError(t, err)
	require.Equal(t, original, actual)
	after, ok := r.secrets.Secret("new")
	require.True(t, ok && after == orphan, "rejected mutation changed the stored secret")
}

func TestPendingRegistrationCannotUseAnOrphanKey(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	r.SetBindingCatalog(BindingCatalog{AdmissionTopics: map[string]bool{"tm_sample": true}})
	control := r.EnableControl(dir, ":65535")
	t.Cleanup(control.Close)
	key, err := r.secrets.Ensure("worker")
	require.NoError(t, err)
	lock := r.secrets.path + ".lock"
	require.NoError(t, os.Remove(lock))
	require.NoError(t, os.Mkdir(lock, 0700))
	entry := DefaultEntry("worker", exampleUpstream)
	entry.Events = []string{"chain.tip"}
	entry.AdmissionTopics = []string{"tm_sample"}
	require.ErrorIs(t, r.Add(entry), ErrRepairPending)
	require.Len(t, r.List(), 1)
	require.True(t, r.AdmissionPaused("tm_sample"))
	_, _, accepted := control.authenticate(eventRequest("/sidecar/v1/events", entry.Name, key, 1, time.Now(), nil), nil, time.Now())
	require.False(t, accepted)
	require.NoError(t, os.Remove(lock))
	require.NoError(t, r.Load())
	require.False(t, r.AdmissionPaused("tm_sample"))
	fresh, ok := r.secrets.Secret(entry.Name)
	require.True(t, ok && fresh != key, "orphan key was reused")
}

func TestUnreadableAddIntentBlocksForwardingAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	catalog := BindingCatalog{AdmissionTopics: map[string]bool{"tm_sample": true}}
	r.SetBindingCatalog(catalog)
	require.NoError(t, r.Add(DefaultEntry("existing", exampleUpstream)))
	orphan, err := r.secrets.Ensure("worker")
	require.NoError(t, err)
	entries, original, err := r.read()
	require.NoError(t, err)
	entry := DefaultEntry("worker", exampleUpstream)
	entry.AdmissionTopics = []string{"tm_sample"}
	entry.instance, err = randomHex(16)
	require.NoError(t, err)
	entries = append(entries, entry)
	fresh, err := randomHex(32)
	require.NoError(t, err)
	names := decisionBindingNames(entries)
	intent := keyIntent{Name: entry.Name, Instance: entry.instance, Secret: fresh, Bindings: &names}
	path := keyIntentPath(r.path)
	require.NoError(t, writeJSON(path, intent))
	data, err := encodeEntries(entries)
	require.NoError(t, err)
	require.NoError(t, writeSidecarJSON(r.path, data))
	require.NoError(t, os.Rename(path, path+".held"))
	require.NoError(t, os.Mkdir(path, 0700))
	require.ErrorIs(t, r.finishMutation(t.Context(), original, sha256.Sum256(data), &intent, nil), ErrRepairPending)

	assertBlocked := func(reg *Registry) {
		t.Helper()
		require.True(t, reg.AdmissionPaused("tm_sample"))
		for _, name := range []string{"worker", "existing"} {
			live, ok := reg.Get(name)
			require.True(t, ok)
			// Even a previously healthy service cannot reserve a forward.
			reg.services[name].status.Healthy = true
			req := httptest.NewRequest(http.MethodGet, "/svc/"+name+"/", nil)
			reservation, failure := reg.Reserve(req, live)
			require.Nil(t, reservation)
			require.Equal(t, "ERR_SIDECAR_UNAVAILABLE", failure.Code)
		}
	}
	assertBlocked(r)
	restarted := New(dir, nil)
	restarted.SetBindingCatalog(catalog)
	require.ErrorIs(t, restarted.Load(), errSecrets)
	assertBlocked(restarted)

	require.NoError(t, os.Remove(path))
	require.NoError(t, os.Rename(path+".held", path))
	require.NoError(t, restarted.load(t.Context(), false))
	require.False(t, restarted.AdmissionPaused("tm_sample"))
	key, ok := restarted.secrets.Secret(entry.Name)
	require.True(t, ok && key == fresh && key != orphan)
}

func TestRegistryMutationRetriesReadbackIOFailureAfterRename(t *testing.T) {
	for _, writeErr := range []error{nil, sitesfile.ErrAtomicWriteDirSync} {
		r := New(t.TempDir(), nil)
		require.NoError(t, r.Add(DefaultEntry("worker", exampleUpstream)))
		entries, original, err := r.read()
		require.NoError(t, err)
		entries[0].Description = "committed"
		data, err := encodeEntries(entries)
		require.NoError(t, err)
		require.NoError(t, writeSidecarJSON(r.path, data))
		held := r.path + ".held"
		require.NoError(t, os.Rename(r.path, held))
		require.NoError(t, os.Symlink(held, r.path))
		require.ErrorIs(t, r.finishMutation(t.Context(), original, sha256.Sum256(data), nil, writeErr), ErrRepairPending)
		require.True(t, r.pending)
		require.NoError(t, os.Rename(held, r.path))
		require.NoError(t, r.load(t.Context(), false))
		require.False(t, r.pending)
		entry, ok := r.Get("worker")
		require.True(t, ok)
		require.Equal(t, "committed", entry.Description)
	}
}
