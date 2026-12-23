package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/stretchr/testify/require"
)

// A state fault blocks every registration with no entries; that is not a
// change of who holds the watch scope. The side-car's watched address and
// claim stay through the fault, and recovery finds them as they were.
func TestWatchScopeStateFaultKeepsClaims(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "steady", []string{"watch"}, nil)
	x := watchTestAddress(t, 1)
	require.Equal(t, http.StatusOK, f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(x)).status)

	path := filepath.Join(f.dir, "sidecar-state.json")
	good, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("damaged"), 0o600))
	require.Error(t, f.Load(), "the damaged state was meant to be a fault")
	require.Empty(t, f.List(), "the fault left no entries")
	require.True(t, watcher.Has(x), "the fault unwatched the side-car's address")

	require.NoError(t, os.WriteFile(path, good, 0o600))
	require.NoError(t, f.Load())
	reply := f.call(t, caller, http.MethodDelete, "/mempool/watch", watchBody(x))
	require.JSONEq(t, `{"removed":1,"watching":0}`, reply.body, "the claim did not survive the fault")
	require.False(t, watcher.Has(x))
}

// An add authorized just before its entry is removed must not leave a claim
// after the removal's prune: the handler confirms the grant under the lock.
func TestWatchScopeAddRacingRemovalLeavesNoClaim(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "racing", []string{"watch"}, nil)
	x := watchTestAddress(t, 1)
	var once sync.Once
	done := make(chan struct{})
	srv.sidecarWatch.hook = func(stage string) {
		switch stage {
		case "add-authorized": // authorized, before the claim: remove the entry now
			once.Do(func() { require.NoError(t, f.Remove("racing")) })
		case "add-done":
			close(done)
		}
	}
	// The removal ends the in-flight request's connection, so the caller may
	// see no answer; the handler itself still runs to its end.
	body := watchBody(x)
	r := f.request(t, http.MethodPost, "/mempool/watch", body)
	f.sign(r, caller, body, time.Now())
	if response, err := f.client.Do(r); err == nil {
		response.Body.Close()
	}
	<-done
	require.False(t, watcher.Has(x), "the add landed after the removal")
	srv.sidecarWatch.mu.Lock()
	defer srv.sidecarWatch.mu.Unlock()
	require.Empty(t, srv.sidecarWatch.owners["racing"], "a claim outlived the entry")
}

// The operator's own add, then its removal, leaves nothing of the operator in
// the books: a side-car that then claims and releases the address leaves it
// unwatched.
func TestWatchOperatorRemovalClearsItsOwnership(t *testing.T) {
	srv, watcher := watchServer(t)
	f := newScopedFixture(t, srv, 0)
	caller := f.add(t, "after", []string{"watch"}, nil)
	x := watchTestAddress(t, 1)
	require.Equal(t, http.StatusOK, operatorWatchCall(srv, http.MethodPost, watchBody(x), "operator-token").Code)
	require.Equal(t, http.StatusOK, operatorWatchCall(srv, http.MethodDelete, watchBody(x), "operator-token").Code)
	require.False(t, watcher.Has(x))
	require.Equal(t, http.StatusOK, f.call(t, caller, http.MethodPost, "/mempool/watch", watchBody(x)).status)
	require.True(t, watcher.Has(x))
	require.Equal(t, http.StatusOK, f.call(t, caller, http.MethodDelete, "/mempool/watch", watchBody(x)).status)
	require.False(t, watcher.Has(x), "the operator's removed add still held the address")
}

func pullFrom(t *testing.T, f *storageUploadFixture, content []byte) (int, map[string]any) {
	t.Helper()
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
		response := pullResponse(http.StatusOK, content, int64(len(content)))
		response.Header.Set("Content-Type", "text/plain")
		return response, nil
	}))
	hash := sha256.Sum256(content)
	return storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
		"sourceURL": "https://public.example/content", "sha256": hex.EncodeToString(hash[:]), "retentionPeriod": 60,
	})
}

// The pull path reports storage.stored like an upload: once the advert is
// minted, and also when the advert is kept for a retry after a submit failure.
func TestStoragePullReportsStoredWhenKept(t *testing.T) {
	content := []byte("pulled and reported")
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])

	f := newStorageUploadFixture(t)
	events := recordStorageEvents(f)
	status, answer := pullFrom(t, f, content)
	require.Equal(t, http.StatusOK, status, answer)
	objects, _, err := f.store.List("", true, 10)
	require.NoError(t, err)
	require.Len(t, objects, 1)
	require.Equal(t, []storageEventRecord{{filestorage.EventStored, hash, int64(len(content)), objects[0].Expiry}}, events())

	kept := newStorageUploadFixtureWithSubmit(t, func(filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(context.Context, overlay.TaggedBEEF) error { return errors.New("submit refused") }
	})
	keptEvents := recordStorageEvents(kept)
	status, _ = pullFrom(t, kept, content)
	require.NotEqual(t, http.StatusOK, status)
	objects, _, err = kept.store.List("", true, 10)
	require.NoError(t, err)
	require.Len(t, objects, 1, "a pull whose submit failed is kept for the retry pass")
	require.Equal(t, []storageEventRecord{{filestorage.EventStored, hash, int64(len(content)), objects[0].Expiry}}, keptEvents())

	// A pull whose advert cannot be minted is deleted and reports nothing.
	refused := newStorageUploadFixture(t)
	refusedEvents := recordStorageEvents(refused)
	refused.wallet.failCreate.Store(true)
	status, _ = pullFrom(t, refused, content)
	require.NotEqual(t, http.StatusOK, status)
	objects, _, err = refused.store.List("", true, 10)
	require.NoError(t, err)
	require.Empty(t, objects)
	require.Empty(t, refusedEvents())
}
