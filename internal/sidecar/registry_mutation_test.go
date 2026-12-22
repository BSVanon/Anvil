package sidecar

import (
	"context"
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
	entry, ok := r.Get("original")
	require.True(t, ok)
	handEdit := testStateWithEdit(t, r, func(state *stateFile) { state.Entries[0].Description = "hand edit" })
	write := r.writeRegistry
	r.writeRegistry = func(data []byte, check func() error) (os.FileInfo, error) {
		return write(data, func() error {
			_, err := write(handEdit, nil)
			require.NoError(t, err)
			return check()
		})
	}
	entry.Description = "requested change"
	require.ErrorIs(t, r.Set(entry), ErrRegistryConflict)
	loaded, _ := r.Get("original")
	require.Equal(t, "hand edit", loaded.Description)
	state, _, err := readState(statePath(r.path))
	require.NoError(t, err)
	require.Equal(t, "hand edit", state.Entries[0].Description)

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
		// A pre-existing file-only registration may have its state on disk
		// before its advisory lock has been created.
		require.NoError(t, os.Remove(r.path+".lock"))
		r.mu.Lock()
		defer r.mu.Unlock()
		go func() {
			res, failure := r.Reserve(req, svc.entry)
			admitted <- admission{res, failure}
		}()
		// While the slot is inaccessible, the reservation must already
		// exclude a concurrent key rotation through the shared writer lock.
		require.Eventually(t, func() bool {
			lock, err := os.Open(r.path + ".lock")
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
	r := New(dir, nil)
	seedLegacyCredential(t, r, "orphan")

	require.NoError(t, r.Load())
	require.NoFileExists(t, filepath.Join(dir, "sidecars.json"))
	_, ok := NewSecrets(dir).Secret("orphan")
	require.False(t, ok)
}

func TestRegistryMutationDetectsHandEditAfterRename(t *testing.T) {
	r := New(t.TempDir(), nil)
	require.NoError(t, r.Add(DefaultEntry("original", exampleUpstream)))
	entry, ok := r.Get("original")
	require.True(t, ok)
	other := New(t.TempDir(), nil)
	require.NoError(t, other.Add(DefaultEntry("replacement", exampleUpstream)))
	handEdit := testStateBytes(t, other)
	write := r.writeRegistry
	r.AfterRegistryWriteForTest(func() {
		_, err := write(handEdit, nil)
		require.NoError(t, err)
	})
	entry.Description = "requested change"
	require.ErrorIs(t, r.Set(entry), ErrRegistryConflict)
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
	require.NoError(t, writeEntries(r.path, []Entry{entry}))
	orphan := seedLegacyCredential(t, r, "new")
	_, before, err := readEntries(r.path)
	require.NoError(t, err)
	r.writeRegistry = stateWriter(statePath(r.path), func(step sitesfile.AtomicWriteStep) error {
		if step == sitesfile.AtomicWriteRename {
			return errors.New("registry rename failed")
		}
		return nil
	})
	require.ErrorIs(t, r.Add(DefaultEntry("new", exampleUpstream)), errSidecarFile)
	require.NoFileExists(t, statePath(r.path))
	require.NoFileExists(t, keyIntentPath(r.path))
	_, after, err := readEntries(r.path)
	require.NoError(t, err)
	require.Equal(t, before, after)
	keys, _, err := r.secrets.readLegacy()
	require.NoError(t, err)
	require.True(t, keys["new"].Key == orphan, "rejected mutation changed the stored secret")

}

func TestPendingRegistrationCannotUseAnOrphanKey(t *testing.T) {
	dir := t.TempDir()
	r := New(dir, nil)
	r.SetBindingCatalog(BindingCatalog{AdmissionTopics: map[string]bool{"tm_sample": true}})
	control := r.EnableControl(dir, ":65535")
	t.Cleanup(control.Close)
	key := seedLegacyCredential(t, r, "worker")
	r.writeRegistry = stateWriter(statePath(r.path), func(step sitesfile.AtomicWriteStep) error {
		if step == sitesfile.AtomicWriteDirSync {
			return errors.New("interrupted directory sync")
		}
		return nil
	})
	entry := DefaultEntry("worker", exampleUpstream)
	entry.Events = []string{"chain.tip"}
	entry.AdmissionTopics = []string{"tm_sample"}
	require.ErrorIs(t, r.Add(entry), ErrRepairPending)
	require.Len(t, r.List(), 1)
	require.True(t, r.AdmissionPaused("tm_sample"))
	_, _, accepted := control.authenticate(eventRequest("/sidecar/v1/events", entry.Name, key, 1, time.Now(), nil), nil, time.Now())
	require.False(t, accepted)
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
	require.NoError(t, writeEntries(r.path, []Entry{DefaultEntry("existing", exampleUpstream)}))
	orphan := seedLegacyCredential(t, r, "worker")
	require.NoError(t, r.Load())
	entry := DefaultEntry("worker", exampleUpstream)
	entry.AdmissionTopics = []string{"tm_sample"}
	path := statePath(r.path)
	r.AfterRegistryWriteForTest(func() {
		require.NoError(t, os.Rename(path, path+".held"))
		require.NoError(t, os.Symlink(path+".held", path))
	})
	require.ErrorIs(t, r.Add(entry), ErrRepairPending)
	committed, _, err := readState(path + ".held")
	require.NoError(t, err)
	fresh := committed.Keys[entry.Name].Key

	assertBlocked := func(reg *Registry) {
		t.Helper()
		require.True(t, reg.AdmissionPaused("tm_sample"))
		for _, name := range []string{"worker", "existing"} {
			live, ok := reg.Get(name)
			if ok {
				reg.services[name].status.Healthy = true
			} else {
				// A fresh process has no trusted registry to publish.
				live, ok = committed.entry(name)
				require.True(t, ok)
			}
			req := httptest.NewRequest(http.MethodGet, "/svc/"+name+"/", nil)
			reservation, failure := reg.Reserve(req, live)
			require.Nil(t, reservation)
			require.Equal(t, "ERR_SIDECAR_UNAVAILABLE", failure.Code)
		}
	}
	assertBlocked(r)
	restarted := New(dir, nil)
	restarted.SetBindingCatalog(catalog)
	require.ErrorIs(t, restarted.Load(), stateError(StateUnreadable))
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
		entry, ok := r.Get("worker")
		require.True(t, ok)
		entry.Description = "committed"
		path := statePath(r.path)
		held := path + ".held"
		write := r.writeRegistry
		r.writeRegistry = func(data []byte, check func() error) (os.FileInfo, error) {
			staged, err := write(data, check)
			require.NoError(t, err)
			require.NoError(t, os.Rename(path, held))
			require.NoError(t, os.Symlink(held, path))
			return staged, writeErr
		}
		require.ErrorIs(t, r.Set(entry), ErrRepairPending)
		require.True(t, r.pending)
		require.NoError(t, os.Rename(held, path))
		require.NoError(t, r.load(t.Context(), false))
		require.False(t, r.pending)
		entry, ok = r.Get("worker")
		require.True(t, ok)
		require.Equal(t, "committed", entry.Description)
	}
}
