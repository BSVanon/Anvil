package api

import (
	"net/http"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
)

// unansweredExpiry and unansweredPrev read the oldest unanswered-renewal
// marker of obj (0 when it has none).
func unansweredExpiry(obj filestorage.Object) int64 {
	if len(obj.UnansweredRenewals) == 0 {
		return 0
	}
	return obj.UnansweredRenewals[0].Expiry
}

func unansweredPrev(obj filestorage.Object) int64 {
	if len(obj.UnansweredRenewals) == 0 {
		return 0
	}
	return obj.UnansweredRenewals[0].PrevExpiry
}

// loseAnotherRenewal is loseRenewal for an object that may already hold
// markers: it checks the successor is admitted and the marker count grew.
func loseAnotherRenewal(t *testing.T, f *storageUploadFixture, prev filestorage.Object, uhrpURL string, minutes int) filestorage.Object {
	t.Helper()
	f.wallet.dropSignResult.Store(true)
	if status, _ := renewAs(t, f, f.operator, uhrpURL, minutes); status != http.StatusInternalServerError {
		t.Fatalf("renew with dropped result = %d", status)
	}
	f.wallet.dropSignResult.Store(false)
	runAdvertRetryPass(t, f)
	got, ok, err := f.store.Get(prev.ID)
	if err != nil || !ok || got.Expiry != prev.Expiry+int64(minutes)*60 || len(got.UnansweredRenewals) != len(prev.UnansweredRenewals)+1 {
		t.Fatalf("second lost renewal not admitted as one more marker: %s markers=%d ok=%v err=%v", renewalState(got), len(got.UnansweredRenewals), ok, err)
	}
	return got
}

// Two lost renewals leave two markers: each retry gets its own answer and
// the object is extended by neither again.
func TestSecondLostRenewalDoesNotReplaceFirstMarker(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObjectAs(t, f, f.operator, []byte("two lost renewals"), 3*24*60)
	a := loseRenewal(t, f, f.operator, before, uhrpURL, 30)
	b := loseAnotherRenewal(t, f, a, uhrpURL, 45)
	createBefore := f.wallet.createCalls.Load()

	status, answer := renewAs(t, f, f.operator, uhrpURL, 30)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(before.Expiry) || answer["newExpiryTime"] != float64(a.Expiry) {
		t.Fatalf("30-minute retry = %d %#v, want marker A's %d -> %d", status, answer, before.Expiry, a.Expiry)
	}
	status, answer = renewAs(t, f, f.operator, uhrpURL, 45)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(a.Expiry) || answer["newExpiryTime"] != float64(b.Expiry) {
		t.Fatalf("45-minute retry = %d %#v, want marker B's %d -> %d", status, answer, a.Expiry, b.Expiry)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore {
		t.Fatalf("CreateAction calls = %d, want %d (both retries answered from markers)", got, createBefore)
	}
	if end, _, _ := f.store.Get(before.ID); end.Expiry != b.Expiry || len(end.UnansweredRenewals) != 0 {
		t.Fatalf("object after both retries = %s markers=%d, want expiry %d and no markers", renewalState(end), len(end.UnansweredRenewals), b.Expiry)
	}
}

// A fifth lost renewal drops the oldest marker; each marker's day runs on its
// own.
func TestUnansweredRenewalMarkersAreBoundedAndAgePerMarker(t *testing.T) {
	f := newStorageUploadFixture(t)
	obj, uhrpURL := uploadStorageObjectAs(t, f, f.operator, []byte("many lost renewals"), 3*24*60)
	for _, m := range []int{30, 45, 60, 75} {
		obj = loseAnotherRenewal(t, f, obj, uhrpURL, m)
		f.clock.Advance(time.Hour)
	}
	if len(obj.UnansweredRenewals) != 4 {
		t.Fatalf("markers = %d, want 4", len(obj.UnansweredRenewals))
	}
	f.wallet.dropSignResult.Store(true)
	if status, _ := renewAs(t, f, f.operator, uhrpURL, 90); status != http.StatusInternalServerError {
		t.Fatalf("renew with dropped result = %d", status)
	}
	f.wallet.dropSignResult.Store(false)
	runAdvertRetryPass(t, f)
	full, _, _ := f.store.Get(obj.ID)
	if len(full.UnansweredRenewals) != 4 || full.UnansweredRenewals[0].Expiry-full.UnansweredRenewals[0].PrevExpiry != 45*60 {
		t.Fatalf("after a fifth lost renewal: %d markers, oldest term %d, want 4 with the 30-minute one dropped",
			len(full.UnansweredRenewals), full.UnansweredRenewals[0].Expiry-full.UnansweredRenewals[0].PrevExpiry)
	}
	// 45-minute marker was set 4 hours before the last; age past its day only.
	f.clock.Advance(20*time.Hour + 30*time.Minute)
	status, _ := renewAs(t, f, f.operator, uhrpURL, 45)
	if status != http.StatusOK {
		t.Fatalf("retry after the first marker's day = %d", status)
	}
	if end, _, _ := f.store.Get(obj.ID); len(end.UnansweredRenewals) != 3 {
		t.Fatalf("markers after the aged-out retry = %d, want 3 (the 45-minute one expired, the real renewal left the rest)", len(end.UnansweredRenewals))
	}
}
