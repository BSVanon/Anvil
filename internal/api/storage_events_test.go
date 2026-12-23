package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

type storageEventRecord struct {
	kind         string
	hash         string
	size, expiry int64
}

// recordStorageEvents hooks f.store as the daemon hooks it to the journal and
// returns what the hooks were told, in order.
func recordStorageEvents(f *storageUploadFixture) func() []storageEventRecord {
	var mu sync.Mutex
	var got []storageEventRecord
	hook := func(kind string) func(string, int64, int64) {
		return func(hash string, size, expiry int64) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, storageEventRecord{kind, hash, size, expiry})
		}
	}
	f.store.SetSidecarEvents(filestorage.EventHooks{
		Stored: hook(filestorage.EventStored), Renewed: hook(filestorage.EventRenewed), Expired: hook(filestorage.EventExpired),
	})
	return func() []storageEventRecord {
		mu.Lock()
		defer mu.Unlock()
		return append([]storageEventRecord(nil), got...)
	}
}

// Each storage family fires on its real trigger, once, with the hash, size and
// expiry of the object: an upload, an admitted renewal (including one the
// retry pass adopted, once, not again when its answer is later carried) and
// the expiry pass.
func TestStorageEventsFireOnRealTriggers(t *testing.T) {
	f := newStorageUploadFixture(t)
	events := recordStorageEvents(f)
	content := []byte("event content")
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])

	obj, uhrpURL := uploadStorageObject(t, f, content)
	want := []storageEventRecord{{filestorage.EventStored, hash, int64(len(content)), obj.Expiry}}
	if got := events(); len(got) != 1 || got[0] != want[0] {
		t.Fatalf("after the upload: %+v, want %+v", got, want)
	}
	if obj.Uploader == "" {
		t.Fatal("test needs an uploader to prove it is not reported")
	}

	if status, answer := renewAs(t, f, f.operator, uhrpURL, 30); status != 200 {
		t.Fatalf("renew = %d %#v", status, answer)
	}
	renewed := obj.Expiry + 30*60
	want = append(want, storageEventRecord{filestorage.EventRenewed, hash, int64(len(content)), renewed})
	if got := events(); len(got) != 2 || got[1] != want[1] {
		t.Fatalf("after the renewal: %+v, want %+v", got, want)
	}

	// A renewal whose answer was lost is admitted by the retry pass: one event
	// then, none when the requester's retry carries its answer.
	loseRenewalNoPass(t, f, f.operator, uhrpURL, 20)
	if got := events(); len(got) != 2 {
		t.Fatalf("a renewal not yet admitted reported: %+v", got)
	}
	runAdvertRetryPass(t, f)
	lost := renewed + 20*60
	want = append(want, storageEventRecord{filestorage.EventRenewed, hash, int64(len(content)), lost})
	if got := events(); len(got) != 3 || got[2] != want[2] {
		t.Fatalf("after the retry pass: %+v, want %+v", got, want)
	}
	if status, _ := renewAs(t, f, f.operator, uhrpURL, 20); status != 200 {
		t.Fatalf("answering the lost renewal = %d", status)
	}
	if got := events(); len(got) != 3 {
		t.Fatalf("the carried answer reported again: %+v", got)
	}

	// Nothing expires early, and an expiry reports once.
	if n, err := f.store.ExpireObjects(); err != nil || n != 0 || len(events()) != 3 {
		t.Fatalf("early expiry pass = %d, %v, %+v", n, err, events())
	}
	f.clock.Advance(time.Unix(lost, 0).Add(time.Hour).Sub(f.clock.Now()))
	if n, err := f.store.ExpireObjects(); err != nil || n != 1 {
		t.Fatalf("expiry pass = %d, %v", n, err)
	}
	want = append(want, storageEventRecord{filestorage.EventExpired, hash, int64(len(content)), lost})
	if got := events(); len(got) != 4 || got[3] != want[3] {
		t.Fatalf("after expiry: %+v, want %+v", got, want)
	}
	if n, _ := f.store.ExpireObjects(); n != 0 || len(events()) != 4 {
		t.Fatalf("a second expiry pass reported again: %d %+v", n, events())
	}
}

// An admin delete and a failed upload are not storage events.
func TestStorageEventsIgnoreDeleteAndRefusedUpload(t *testing.T) {
	f := newStorageUploadFixture(t)
	events := recordStorageEvents(f)
	obj, _ := uploadStorageObject(t, f, []byte("to delete"))
	if len(events()) != 1 {
		t.Fatalf("upload events: %+v", events())
	}
	if err := f.store.Delete(obj.ID); err != nil {
		t.Fatal(err)
	}
	if len(events()) != 1 {
		t.Fatalf("a delete reported: %+v", events())
	}
	if status, _ := renewAs(t, f, f.operator, "uhrp://missing", 30); status == 200 || len(events()) != 1 {
		t.Fatalf("a refused renewal reported: %d %+v", status, events())
	}
}

func uploadAttempt(t *testing.T, f *storageUploadFixture, data []byte) int {
	t.Helper()
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": len(data), "retentionPeriod": 60,
	})
	uploadURL, _ := issued["uploadURL"].(string)
	if status != http.StatusOK || uploadURL == "" {
		t.Fatalf("upload issue = %d %#v", status, issued)
	}
	return storageDirectPut(t, f, uploadURL, data).Code
}

// storage.stored reports an upload only once the node keeps it. An upload that
// is deleted because its advert could not be minted reports nothing; one whose
// advert fails to submit is kept and retried, so it reports.
func TestStorageStoredReportsOnlyKeptUploads(t *testing.T) {
	f := newStorageUploadFixture(t)
	events := recordStorageEvents(f)
	f.wallet.failCreate.Store(true)
	if code := uploadAttempt(t, f, []byte("never advertised")); code == http.StatusOK {
		t.Fatalf("upload with a refusing wallet = %d", code)
	}
	f.wallet.failCreate.Store(false)
	if objects, _, err := f.store.List("", true, 10); err != nil || len(objects) != 0 {
		t.Fatalf("the failed upload is still stored: %+v %v", objects, err)
	}
	if got := events(); len(got) != 0 {
		t.Fatalf("a deleted upload reported: %+v", got)
	}

	kept := newStorageUploadFixtureWithSubmit(t, func(filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(context.Context, overlay.TaggedBEEF) error { return errors.New("submit refused") }
	})
	keptEvents := recordStorageEvents(kept)
	data := []byte("kept for retry")
	if code := uploadAttempt(t, kept, data); code == http.StatusOK {
		t.Fatalf("upload with a refusing submit = %d", code)
	}
	objects, _, err := kept.store.List("", true, 10)
	sum := sha256.Sum256(data)
	if err != nil || len(objects) != 1 {
		t.Fatalf("the kept upload is gone: %+v %v", objects, err)
	}
	want := storageEventRecord{filestorage.EventStored, hex.EncodeToString(sum[:]), int64(len(data)), objects[0].Expiry}
	if got := keptEvents(); len(got) != 1 || got[0] != want {
		t.Fatalf("a kept upload reported %+v, want [%+v]", got, want)
	}
}
