package api

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// The unanswered-renewal marker answers only the request it was made for:
// the same uploader (a BRC-31 identity, or the operator), the same term, and
// within 24 hours of the retry pass admitting it. Every other /renew of the
// object is a real renewal, priced and paid, extending from the current
// expiry, and the marker stays until it is matched or its day passes.

func renewAs(t *testing.T, f *storageUploadFixture, caller sdkwallet.Interface, uhrpURL string, minutes int) (int, map[string]any) {
	t.Helper()
	return storageAuthFetch(t, f, caller, http.MethodPost, "/renew", map[string]any{
		"uhrpUrl": uhrpURL, "additionalMinutes": minutes,
	})
}

// uploadStorageObjectAs stores data for caller with the given retention and
// returns the object and its UHRP URL.
func uploadStorageObjectAs(t *testing.T, f *storageUploadFixture, caller sdkwallet.Interface, data []byte, retentionMinutes int) (filestorage.Object, string) {
	t.Helper()
	status, issued := storageAuthFetch(t, f, caller, http.MethodPost, "/upload", map[string]any{
		"fileSize": len(data), "retentionPeriod": retentionMinutes,
	})
	uploadURL, _ := issued["uploadURL"].(string)
	if status != http.StatusOK || issued["status"] != "success" || uploadURL == "" {
		t.Fatalf("upload issue = %d %#v", status, issued)
	}
	if put := storageDirectPut(t, f, uploadURL, data); put.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", put.Code, put.Body.String())
	}
	hash := sha256.Sum256(data)
	obj, ok, err := f.store.FindByHash(hex.EncodeToString(hash[:]), "")
	if err != nil || !ok {
		t.Fatalf("stored object not found: ok=%v err=%v", ok, err)
	}
	uhrpURL, err := sdkstorage.GetURLForHash(hash[:])
	if err != nil {
		t.Fatal(err)
	}
	return obj, uhrpURL
}

// loseRenewal has caller renew the object by minutes with the wallet's sign
// result dropped (the caller sees a 500, payment kept), then runs the retry
// pass, which adopts the signed successor and sets the marker. It returns the
// object as admitted.
func loseRenewal(t *testing.T, f *storageUploadFixture, caller sdkwallet.Interface, before filestorage.Object, uhrpURL string, minutes int) filestorage.Object {
	t.Helper()
	f.wallet.dropSignResult.Store(true)
	if status, _ := renewAs(t, f, caller, uhrpURL, minutes); status != http.StatusInternalServerError {
		t.Fatalf("renew with dropped result = %d", status)
	}
	f.wallet.dropSignResult.Store(false)
	runAdvertRetryPass(t, f)
	wantExpiry := before.Expiry + int64(minutes)*60
	admitted, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || admitted.Expiry != wantExpiry || admitted.AdvertOutpoint == before.AdvertOutpoint || admitted.PendingAdvertOutpoint != "" {
		t.Fatalf("retry pass did not admit the successor: %s ok=%v err=%v", renewalState(admitted), ok, err)
	}
	if admitted.UnansweredRenewalExpiry != wantExpiry || admitted.UnansweredRenewalPrevExpiry != before.Expiry {
		t.Fatalf("admitted successor carries no unanswered marker: %s", renewalState(admitted))
	}
	return admitted
}

// assertRealRenewal checks that a /renew answer extended the object from
// the expiry it had (from) by minutes with one more CreateAction.
func assertRealRenewal(t *testing.T, f *storageUploadFixture, status int, answer map[string]any, from int64, minutes int, createBefore int64) {
	t.Helper()
	want := from + int64(minutes)*60
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(from) || answer["newExpiryTime"] != float64(want) {
		t.Fatalf("renew = %d %#v, want a real extension %d -> %d", status, answer, from, want)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls = %d, want %d (a real renewal mints)", got, createBefore+1)
	}
}

// The same uploader renewing by a different term is not the lost renewal:
// it is a real one, and the marker stays for the retry it was made for.
func TestUnansweredRenewalMarkerIgnoresDifferentTerm(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("different term"))
	marked := loseRenewal(t, f, f.operator, before, uhrpURL, 30)
	createBefore := f.wallet.createCalls.Load()
	status, answer := renewAs(t, f, f.operator, uhrpURL, 45)
	assertRealRenewal(t, f, status, answer, marked.Expiry, 45, createBefore)
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != marked.Expiry+45*60 || after.UnansweredRenewalExpiry != marked.UnansweredRenewalExpiry || after.UnansweredRenewalPrevExpiry != before.Expiry {
		t.Fatalf("object after the real renewal = %s err=%v, want the marker kept", renewalState(after), err)
	}
	// The retry the marker was made for still gets its answer, with no
	// wallet action, and clears it.
	status, answer = renewAs(t, f, f.operator, uhrpURL, 30)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(before.Expiry) || answer["newExpiryTime"] != float64(marked.Expiry) {
		t.Fatalf("matching retry = %d %#v, want the lost renewal's %d -> %d", status, answer, before.Expiry, marked.Expiry)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls after the matching retry = %d, want %d (no wallet action)", got, createBefore+1)
	}
	if cleared, _, _ := f.store.Get(before.ID); cleared.UnansweredRenewalExpiry != 0 || cleared.Expiry != marked.Expiry+45*60 {
		t.Fatalf("object after the matching retry = %s, want the marker cleared and the real extension kept", renewalState(cleared))
	}
}

// Another identity renewing by the same term is not the lost renewal
// either: the operator's lost renewal of a customer's file is not answered
// to the customer, and the customer's own renewal is a real one.
func TestUnansweredRenewalMarkerIgnoresOtherIdentity(t *testing.T) {
	f := newStorageUploadFixture(t)
	_, _, customer := newKeyWallet(t)
	before, uhrpURL := uploadStorageObjectAs(t, f, customer, []byte("other identity"), 60)
	marked := loseRenewal(t, f, f.operator, before, uhrpURL, 30)
	createBefore := f.wallet.createCalls.Load()
	status, answer := renewAs(t, f, customer, uhrpURL, 30)
	assertRealRenewal(t, f, status, answer, marked.Expiry, 30, createBefore)
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.UnansweredRenewalExpiry != marked.Expiry || after.UnansweredRenewalPrevExpiry != before.Expiry {
		t.Fatalf("object after the customer's renewal = %s err=%v, want the operator's marker kept", renewalState(after), err)
	}
	status, answer = renewAs(t, f, f.operator, uhrpURL, 30)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(before.Expiry) || answer["newExpiryTime"] != float64(marked.Expiry) {
		t.Fatalf("operator retry = %d %#v, want the lost renewal's %d -> %d", status, answer, before.Expiry, marked.Expiry)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls after the operator's retry = %d, want %d (no wallet action)", got, createBefore+1)
	}
}

// A matching retry more than 24 hours after the marker was set is a real
// renewal, and the marker is gone.
func TestUnansweredRenewalMarkerExpiresAfterADay(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObjectAs(t, f, f.operator, []byte("stale marker"), 3*24*60)
	marked := loseRenewal(t, f, f.operator, before, uhrpURL, 30)
	f.clock.Advance(24*time.Hour + time.Minute)
	createBefore := f.wallet.createCalls.Load()
	status, answer := renewAs(t, f, f.operator, uhrpURL, 30)
	assertRealRenewal(t, f, status, answer, marked.Expiry, 30, createBefore)
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != marked.Expiry+30*60 || after.UnansweredRenewalExpiry != 0 || after.UnansweredRenewalPrevExpiry != 0 {
		t.Fatalf("object after the stale retry = %s err=%v, want the marker gone", renewalState(after), err)
	}
}

// A customer's lost renewal is marked with the customer's identity (noted
// before the wallet acted): the operator's renewal of the same term is a
// real one, and the customer's retry is answered without a wallet action.
func TestUnansweredRenewalMarkerNamesTheCustomer(t *testing.T) {
	f := newStorageUploadFixture(t)
	_, _, customer := newKeyWallet(t)
	before, uhrpURL := uploadStorageObjectAs(t, f, customer, []byte("customer marker"), 60)
	marked := loseRenewal(t, f, customer, before, uhrpURL, 30)
	createBefore := f.wallet.createCalls.Load()
	status, answer := renewAs(t, f, f.operator, uhrpURL, 30)
	assertRealRenewal(t, f, status, answer, marked.Expiry, 30, createBefore)
	status, answer = renewAs(t, f, customer, uhrpURL, 30)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(before.Expiry) || answer["newExpiryTime"] != float64(marked.Expiry) {
		t.Fatalf("customer retry = %d %#v, want the lost renewal's %d -> %d", status, answer, before.Expiry, marked.Expiry)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls after the customer's retry = %d, want %d (no wallet action)", got, createBefore+1)
	}
	if cleared, _, _ := f.store.Get(before.ID); cleared.UnansweredRenewalExpiry != 0 || cleared.Expiry != marked.Expiry+30*60 {
		t.Fatalf("object after the customer's retry = %s, want the marker cleared", renewalState(cleared))
	}
}
