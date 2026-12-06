package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// A renewal the node finalized but never answered (the caller saw a 500) can
// be admitted by the background retry pass before the caller retries. The
// pass then leaves a durable "renewed, not yet answered" marker on the object;
// the next /renew for that object answers the adopted expiry and clears the
// marker with no wallet action, so one ambiguous renewal is one CreateAction
// and one SignAction however the race falls. A later /renew is a real one.
// The marker answers only the retry it was made for (same caller, same term,
// within a day): storage_renew_marker_test.go.

func renewOnce(t *testing.T, f *storageUploadFixture, uhrpURL string, minutes int) (int, map[string]any) {
	t.Helper()
	return storageAuthFetch(t, f, f.operator, http.MethodPost, "/renew", map[string]any{
		"uhrpUrl": uhrpURL, "additionalMinutes": minutes,
	})
}

// renewalState names the fields these tests reason about, without the BEEF.
func renewalState(obj filestorage.Object) string {
	return fmt.Sprintf("{expiry %d advert %q pending %q pendingExpiry %d unanswered %d after %d}",
		obj.Expiry, obj.AdvertOutpoint, obj.PendingAdvertOutpoint, obj.PendingAdvertExpiry, obj.UnansweredRenewalExpiry, obj.UnansweredRenewalPrevExpiry)
}

func runAdvertRetryPass(t *testing.T, f *storageUploadFixture) {
	t.Helper()
	if _, err := f.store.RetryAdvertisements(context.Background(), f.srv.storageInstalled().advertiser); err != nil {
		t.Fatal(err)
	}
}

// assertRenewalAnsweredOnce checks that the retry pass admitted the 30-minute
// renewal with a marker, that the retried /renew answers it without a wallet
// action, and that the following /renew is a real renewal again.
func assertRenewalAnsweredOnce(t *testing.T, f *storageUploadFixture, before filestorage.Object, uhrpURL string, createBefore, signBefore int64) {
	t.Helper()
	wantExpiry := before.Expiry + 30*60
	admitted, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || admitted.Expiry != wantExpiry || admitted.AdvertOutpoint == before.AdvertOutpoint || admitted.AdvertOutpoint == "" || admitted.PendingAdvertOutpoint != "" {
		t.Fatalf("retry pass did not admit the successor: %s ok=%v err=%v", renewalState(admitted), ok, err)
	}
	if admitted.UnansweredRenewalExpiry != wantExpiry || admitted.UnansweredRenewalPrevExpiry != before.Expiry {
		t.Fatalf("admitted successor carries no unanswered marker: %s", renewalState(admitted))
	}
	// The stock client retries the same request: the same caller, the same
	// 30 minutes (another term, or another caller, is a real renewal; see
	// storage_renew_marker_test.go).
	status, answer := renewOnce(t, f, uhrpURL, 30)
	if status != http.StatusOK || answer["status"] != "success" {
		t.Fatalf("retried renew = %d %#v", status, answer)
	}
	if got, prev := answer["newExpiryTime"], answer["prevExpiryTime"]; got != float64(wantExpiry) || prev != float64(before.Expiry) {
		t.Fatalf("retried renew answered %v after %v, want the adopted %d after %d", got, prev, wantExpiry, before.Expiry)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls = %d, want %d (one renewal in total)", got, createBefore+1)
	}
	if got := f.wallet.signCalls.Load(); got != signBefore+1 {
		t.Fatalf("SignAction calls = %d, want %d (one renewal in total)", got, signBefore+1)
	}
	answered, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || answered.Expiry != wantExpiry || answered.AdvertOutpoint != admitted.AdvertOutpoint ||
		answered.UnansweredRenewalExpiry != 0 || answered.UnansweredRenewalPrevExpiry != 0 {
		t.Fatalf("acknowledged object = %s ok=%v err=%v, want the adopted advert with the marker cleared", renewalState(answered), ok, err)
	}
	// The marker is consumed once: the next renewal is a real one.
	status, answer = renewOnce(t, f, uhrpURL, 45)
	if status != http.StatusOK || answer["newExpiryTime"] != float64(wantExpiry+45*60) || answer["prevExpiryTime"] != float64(wantExpiry) {
		t.Fatalf("following renew = %d %#v, want a real extension from %d", status, answer, wantExpiry)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+2 {
		t.Fatalf("CreateAction calls after the next renewal = %d, want %d", got, createBefore+2)
	}
}

// The wallet signed the renewal but its result was lost: the retry pass
// adopts the signed successor from the wallet before the caller retries.
func TestReconcilerWinsRenewRetryDoesNotSpendTwice(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("reconciler wins"))
	createBefore, signBefore := f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	f.wallet.dropSignResult.Store(true)
	if status, _ := renewOnce(t, f, uhrpURL, 30); status != http.StatusInternalServerError {
		t.Fatalf("renew with dropped result = %d", status)
	}
	f.wallet.dropSignResult.Store(false)
	unchanged, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || unchanged.AdvertOutpoint != before.AdvertOutpoint || unchanged.Expiry != before.Expiry {
		t.Fatalf("failed renewal changed the current advert: %s ok=%v err=%v", renewalState(unchanged), ok, err)
	}
	runAdvertRetryPass(t, f)
	assertRenewalAnsweredOnce(t, f, before, uhrpURL, createBefore, signBefore)
}

// The renewal was recorded as pending but its overlay submit failed: the
// retry pass submits and admits it before the caller retries.
func TestReconcilerWinsPendingRenewalSubmitDoesNotSpendTwice(t *testing.T) {
	var failSubmit atomic.Bool
	f := newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if failSubmit.Load() {
				return errors.New("submit unavailable")
			}
			return next(ctx, tagged)
		}
	})
	before, uhrpURL := uploadStorageObject(t, f, []byte("pending renewal"))
	createBefore, signBefore := f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	failSubmit.Store(true)
	if status, _ := renewOnce(t, f, uhrpURL, 30); status != http.StatusInternalServerError {
		t.Fatalf("renew with failing submit = %d", status)
	}
	failSubmit.Store(false)
	pending, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || pending.PendingAdvertOutpoint == "" || pending.Expiry != before.Expiry+30*60 {
		t.Fatalf("failed submit did not leave the renewal pending: %s ok=%v err=%v", renewalState(pending), ok, err)
	}
	runAdvertRetryPass(t, f)
	assertRenewalAnsweredOnce(t, f, before, uhrpURL, createBefore, signBefore)
}
