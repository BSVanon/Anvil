package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

func TestAdvertRetryAdoptsWalletOutputAfterDroppedResult(t *testing.T) {
	var failSubmit atomic.Bool
	failSubmit.Store(true)
	attempted := make(chan struct{}, 2)
	f := newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if failSubmit.Load() {
				attempted <- struct{}{}
				return errors.New("submit unavailable")
			}
			return next(ctx, tagged)
		}
	})
	f.wallet.dropCreateResult.Store(true)
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 7, "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatal(issued)
	}
	if put := storageDirectPut(t, f, issued["uploadURL"].(string), []byte("dropped")); put.Code != http.StatusInternalServerError {
		t.Fatalf("PUT = %d %s", put.Code, put.Body.String())
	}
	select {
	case <-attempted:
	case <-time.After(10 * time.Second):
		t.Fatal("retry did not adopt and submit the wallet output")
	}
	if calls := f.wallet.createCalls.Load(); calls != 1 {
		t.Fatalf("CreateAction calls = %d, want 1", calls)
	}
	if state := f.store.Status(); state.FileCount != 1 || state.PendingAdverts != 1 {
		t.Fatalf("failed result did not keep one pending object: %+v", state)
	}
	f.wallet.dropCreateResult.Store(false)
	failSubmit.Store(false)
	retryAdvertsUntilRecovered(t, f)
	assertSingleRecoveredAdvert(t, f)
}

func TestMalformedFinalizedAdvertResultKeepsAndRecoversObject(t *testing.T) {
	var failSubmit atomic.Bool
	failSubmit.Store(true)
	attempted := make(chan struct{}, 2)
	f := newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if failSubmit.Load() {
				attempted <- struct{}{}
				return errors.New("submit unavailable")
			}
			return next(ctx, tagged)
		}
	})
	f.wallet.malformedCreateResult.Store(true)
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 9, "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatal(issued)
	}
	if put := storageDirectPut(t, f, issued["uploadURL"].(string), []byte("malformed")); put.Code != http.StatusInternalServerError {
		t.Fatalf("PUT = %d %s", put.Code, put.Body.String())
	}
	select {
	case <-attempted:
	case <-time.After(10 * time.Second):
		t.Fatal("retry did not recover the malformed wallet result")
	}
	if calls := f.wallet.createCalls.Load(); calls != 1 {
		t.Fatalf("CreateAction calls = %d, want 1", calls)
	}
	f.wallet.malformedCreateResult.Store(false)
	failSubmit.Store(false)
	retryAdvertsUntilRecovered(t, f)
	assertSingleRecoveredAdvert(t, f)
}

func TestRenewRetryAdoptsSignedSuccessorOnce(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("signed successor"))
	createBefore, signBefore := f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	f.wallet.dropSignResult.Store(true)
	status, _ := storageAuthFetch(t, f, f.operator, http.MethodPost, "/renew", map[string]any{
		"uhrpUrl": uhrpURL, "additionalMinutes": 30,
	})
	if status != http.StatusInternalServerError {
		t.Fatalf("renew with dropped result = %d", status)
	}
	unchanged, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || unchanged.Expiry != before.Expiry || unchanged.AdvertOutpoint != before.AdvertOutpoint {
		t.Fatalf("unrecorded successor changed object = %+v, ok=%v err=%v", unchanged, ok, err)
	}
	f.wallet.dropSignResult.Store(false)
	// The retry carries the same term; a different term inside this window is
	// a real renewal (storage_renew_window_test.go).
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/renew", map[string]any{
		"uhrpUrl": uhrpURL, "additionalMinutes": 30,
	})
	if status != http.StatusOK {
		t.Fatalf("retried renew = %d %#v", status, answer)
	}
	wantExpiry := before.Expiry + 30*60
	if got := int64(answer["newExpiryTime"].(float64)); got != wantExpiry {
		t.Fatalf("retried expiry = %d, want signed successor %d", got, wantExpiry)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls = %d, want %d", got, createBefore+1)
	}
	if got := f.wallet.signCalls.Load(); got != signBefore+1 {
		t.Fatalf("SignAction calls = %d, want %d", got, signBefore+1)
	}
	after, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || after.Expiry != wantExpiry || after.AdvertOutpoint == before.AdvertOutpoint {
		t.Fatalf("adopted successor = %+v, ok=%v err=%v", after, ok, err)
	}
}

func TestAdvertRetryBacksOffAndStopsOnClose(t *testing.T) {
	attempted := make(chan struct{}, 4)
	f := newStorageUploadFixtureWithSubmit(t, func(filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(context.Context, overlay.TaggedBEEF) error {
			attempted <- struct{}{}
			return errors.New("submit unavailable")
		}
	})
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 7, "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatal(issued)
	}
	if put := storageDirectPut(t, f, issued["uploadURL"].(string), []byte("backoff")); put.Code != http.StatusInternalServerError {
		t.Fatalf("PUT = %d %s", put.Code, put.Body.String())
	}
	for i := 0; i < 2; i++ {
		select {
		case <-attempted:
		case <-time.After(10 * time.Second):
			t.Fatalf("submit attempt %d did not arrive", i+1)
		}
	}
	select {
	case <-attempted:
		t.Fatal("retry did not back off after failure")
	case <-time.After(200 * time.Millisecond):
	}
	closed := make(chan error, 1)
	go func() { closed <- f.store.Close() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("store close left advertisement retry running")
	}
}

func TestUploadExpiryBoundsReservationAndCommittedObject(t *testing.T) {
	f := newStorageUploadFixtureConfigured(t, nil, func(opts *filestorage.Options) {
		opts.MinRetentionMinutes = 1
		opts.UploadWindowMinutes = 60
	})
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 4, "retentionPeriod": 1,
	})
	if status != http.StatusOK {
		t.Fatal(issued)
	}
	firstURL, err := url.Parse(issued["uploadURL"].(string))
	if err != nil {
		t.Fatal(err)
	}
	firstExpiry, err := time.Parse(time.RFC3339, firstURL.Query().Get("expiry"))
	if err != nil {
		t.Fatal(err)
	}
	firstID := firstURL.Query().Get("objectID")
	reservation, ok := f.store.Reservation(firstID)
	if !ok || !reservation.Expires.Equal(firstExpiry) || !reservation.UploadExpiry.Equal(firstExpiry) {
		t.Fatalf("reservation = %+v, ok=%v, want expiry %v", reservation, ok, firstExpiry)
	}
	f.clock.Advance(firstExpiry.Sub(f.clock.Now()) + time.Nanosecond)
	put := storageDirectPut(t, f, issued["uploadURL"].(string), []byte("late"))
	var refused map[string]any
	if err := json.Unmarshal(put.Body.Bytes(), &refused); err != nil {
		t.Fatal(err)
	}
	if put.Code != http.StatusGone || refused["code"] != "ERR_UPLOAD_EXPIRED" {
		t.Fatalf("expired PUT = %d %#v", put.Code, refused)
	}
	if _, ok := f.store.Reservation(firstID); ok || f.store.Status().Reserved != 0 {
		t.Fatalf("expired upload kept reservation: %+v", f.store.Status())
	}

	status, issued = storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 4, "retentionPeriod": 1,
	})
	if status != http.StatusOK {
		t.Fatal(issued)
	}
	secondURL, err := url.Parse(issued["uploadURL"].(string))
	if err != nil {
		t.Fatal(err)
	}
	secondExpiry, err := time.Parse(time.RFC3339, secondURL.Query().Get("expiry"))
	if err != nil {
		t.Fatal(err)
	}
	if put := storageDirectPut(t, f, issued["uploadURL"].(string), []byte("live")); put.Code != http.StatusOK {
		t.Fatalf("live PUT = %d %s", put.Code, put.Body.String())
	}
	stored, ok, err := f.store.Get(secondURL.Query().Get("objectID"))
	if err != nil || !ok || stored.Expiry != secondExpiry.Unix() {
		t.Fatalf("stored expiry = %+v, ok=%v err=%v, want %d", stored, ok, err, secondExpiry.Unix())
	}
}

// retryAdvertsUntilRecovered runs the retry pass until the one stored object
// has its admitted advert, with a deadline. The background retry that the
// failed PUT woke may hold the advert lock when the explicit pass runs, and
// that pass then skips the object without an error; the next pass, or the
// background one finishing, completes it.
func retryAdvertsUntilRecovered(t *testing.T, f *storageUploadFixture) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := f.store.RetryAdvertisements(context.Background(), f.srv.storageInstalled().advertiser); err != nil {
			t.Fatal(err)
		}
		objects, _, err := f.store.List("", false, 10)
		if err == nil && len(objects) == 1 && objects[0].AdvertOutpoint != "" && objects[0].PendingAdvertOutpoint == "" {
			return
		}
		if time.Now().After(deadline) {
			return // assertSingleRecoveredAdvert reports the state
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func assertSingleRecoveredAdvert(t *testing.T, f *storageUploadFixture) {
	t.Helper()
	objects, _, err := f.store.List("", false, 10)
	if err != nil || len(objects) != 1 || objects[0].AdvertOutpoint == "" || objects[0].PendingAdvertOutpoint != "" {
		t.Fatalf("recovered objects = %+v, err=%v", objects, err)
	}
	if calls := f.wallet.createCalls.Load(); calls != 1 {
		t.Fatalf("CreateAction calls after recovery = %d, want 1", calls)
	}
}
