package api

import (
	"context"
	"net/http"
	"testing"

	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// The window between a lost wallet result and the retry pass adopting the
// signed successor: a /renew that arrives in it finds the successor through
// wallet recovery. It is answered with that renewal only if it is the request
// the renewal was made for (same requester, same term); any other request is
// a real renewal from the recovered expiry, and the recovered one is adopted
// with its marker for the retry it belongs to.

// loseRenewalNoPass has caller renew by minutes with the wallet's sign result
// dropped and does not run the retry pass.
func loseRenewalNoPass(t *testing.T, f *storageUploadFixture, caller sdkwallet.Interface, uhrpURL string, minutes int) {
	t.Helper()
	f.wallet.dropSignResult.Store(true)
	if status, _ := renewAs(t, f, caller, uhrpURL, minutes); status != http.StatusInternalServerError {
		t.Fatalf("renew with dropped result = %d", status)
	}
	f.wallet.dropSignResult.Store(false)
}

// The same requester retrying the same term inside the window gets the lost
// renewal once: one CreateAction, one SignAction, one extension, no marker.
func TestRenewInsideWindowSameTermAnswersLostRenewalOnce(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("window same term"))
	createBefore, signBefore := f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	loseRenewalNoPass(t, f, f.operator, uhrpURL, 30)
	status, answer := renewAs(t, f, f.operator, uhrpURL, 30)
	want := before.Expiry + 30*60
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(before.Expiry) || answer["newExpiryTime"] != float64(want) {
		t.Fatalf("same-term retry = %d %#v, want the lost renewal %d -> %d", status, answer, before.Expiry, want)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls = %d, want %d", got, createBefore+1)
	}
	if got := f.wallet.signCalls.Load(); got != signBefore+1 {
		t.Fatalf("SignAction calls = %d, want %d", got, signBefore+1)
	}
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != want || unansweredExpiry(after) != 0 || after.PendingAdvertOutpoint != "" {
		t.Fatalf("object = %s err=%v, want one extension to %d and no marker", renewalState(after), err, want)
	}
	// The retry pass finds nothing to adopt, and the next renewal is real.
	runAdvertRetryPass(t, f)
	status, answer = renewAs(t, f, f.operator, uhrpURL, 45)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(want) || answer["newExpiryTime"] != float64(want+45*60) {
		t.Fatalf("following renew = %d %#v, want a real extension from %d", status, answer, want)
	}
}

// The same requester retrying with another term inside the window gets the
// new term from the recovered expiry, and the lost renewal stays marked for
// its own retry.
func TestRenewInsideWindowDifferentTermExtendsByNewTerm(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("window different term"))
	loseRenewalNoPass(t, f, f.operator, uhrpURL, 30)
	createBefore, signBefore := f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	lost := before.Expiry + 30*60
	status, answer := renewAs(t, f, f.operator, uhrpURL, 45)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(lost) || answer["newExpiryTime"] != float64(lost+45*60) {
		t.Fatalf("different-term renew = %d %#v, want a real extension %d -> %d", status, answer, lost, lost+45*60)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls = %d, want %d (the new term mints)", got, createBefore+1)
	}
	if got := f.wallet.signCalls.Load(); got != signBefore+1 {
		t.Fatalf("SignAction calls = %d, want %d", got, signBefore+1)
	}
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != lost+45*60 || unansweredExpiry(after) != lost || unansweredPrev(after) != before.Expiry {
		t.Fatalf("object = %s err=%v, want expiry %d with the lost renewal marked", renewalState(after), err, lost+45*60)
	}
	// The retry the lost renewal was made for gets its answer with no wallet
	// action and clears the marker; the total stays both extensions.
	status, answer = renewAs(t, f, f.operator, uhrpURL, 30)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(before.Expiry) || answer["newExpiryTime"] != float64(lost) {
		t.Fatalf("matching retry = %d %#v, want the lost renewal %d -> %d", status, answer, before.Expiry, lost)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls after the matching retry = %d, want %d", got, createBefore+1)
	}
	if cleared, _, _ := f.store.Get(before.ID); unansweredExpiry(cleared) != 0 || cleared.Expiry != lost+45*60 {
		t.Fatalf("object after the matching retry = %s, want the marker cleared", renewalState(cleared))
	}
}

// Another identity asking for the same term inside the window is not the
// requester the lost renewal was made for: its renewal is real too.
func TestRenewInsideWindowOtherIdentityIsRealRenewal(t *testing.T) {
	f := newStorageUploadFixture(t)
	_, _, customer := newKeyWallet(t)
	before, uhrpURL := uploadStorageObjectAs(t, f, customer, []byte("window other identity"), 60)
	loseRenewalNoPass(t, f, f.operator, uhrpURL, 30)
	createBefore := f.wallet.createCalls.Load()
	lost := before.Expiry + 30*60
	status, answer := renewAs(t, f, customer, uhrpURL, 30)
	assertRealRenewal(t, f, status, answer, lost, 30, createBefore)
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != lost+30*60 || len(after.UnansweredRenewals) != 1 || after.UnansweredRenewals[0].Uploader != "" || after.UnansweredRenewals[0].Expiry != lost {
		t.Fatalf("object = %s %+v err=%v, want the operator's (not the customer's) lost renewal marked", renewalState(after), after.UnansweredRenewals, err)
	}
	status, answer = renewAs(t, f, f.operator, uhrpURL, 30)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(before.Expiry) || answer["newExpiryTime"] != float64(lost) {
		t.Fatalf("operator retry = %d %#v, want the lost renewal %d -> %d", status, answer, before.Expiry, lost)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls after the operator's retry = %d, want %d (no wallet action)", got, createBefore+1)
	}
}

// A customer's lost renewal, then the operator asking for the same term
// inside the window: the operator's is a real renewal, the marker keeps the
// customer as the requester it was made for, and the customer's retry is
// answered once with no wallet action.
func TestRenewInsideWindowOperatorRenewalKeepsCustomerMarker(t *testing.T) {
	f := newStorageUploadFixture(t)
	_, customerHex, customer := newKeyWallet(t)
	before, uhrpURL := uploadStorageObjectAs(t, f, customer, []byte("window customer marker"), 60)
	loseRenewalNoPass(t, f, customer, uhrpURL, 30)
	createBefore := f.wallet.createCalls.Load()
	lost := before.Expiry + 30*60
	status, answer := renewAs(t, f, f.operator, uhrpURL, 30)
	assertRealRenewal(t, f, status, answer, lost, 30, createBefore)
	after, _, err := f.store.Get(before.ID)
	if err != nil || len(after.UnansweredRenewals) != 1 || after.UnansweredRenewals[0].Uploader != customerHex || after.UnansweredRenewals[0].Expiry != lost {
		t.Fatalf("object = %s %+v err=%v, want the customer's marker for %d", renewalState(after), after.UnansweredRenewals, err, lost)
	}
	status, answer = renewAs(t, f, customer, uhrpURL, 30)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(before.Expiry) || answer["newExpiryTime"] != float64(lost) {
		t.Fatalf("customer retry = %d %#v, want the lost renewal %d -> %d", status, answer, before.Expiry, lost)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls after the customer's retry = %d, want %d (no wallet action)", got, createBefore+1)
	}
	if again, _, _ := f.store.Get(before.ID); unansweredExpiry(again) != 0 || again.Expiry != lost+30*60 {
		t.Fatalf("after the customer's retry = %s, want the marker consumed once", renewalState(again))
	}
}

// An absolute-expiry renewal that would not move the expiry later is refused
// before the wallet mints, including right after it adopted a lost renewal.
func TestRenewObjectRefusesExpiryThatDoesNotMoveForward(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("absolute expiry"))
	advertiser := f.srv.storageInstalled().advertiser
	createBefore := f.wallet.createCalls.Load()
	if _, _, err := f.store.RenewObject(context.Background(), advertiser, before.ID, "", before.Expiry); err == nil {
		t.Fatal("a renewal to the current expiry succeeded")
	}
	loseRenewalNoPass(t, f, f.operator, uhrpURL, 30)
	createBefore = f.wallet.createCalls.Load()
	lost := before.Expiry + 30*60
	if _, _, err := f.store.RenewObject(context.Background(), advertiser, before.ID, "", before.Expiry+20*60); err == nil {
		t.Fatal("a renewal that moves the recovered expiry backwards succeeded")
	}
	if got := f.wallet.createCalls.Load(); got != createBefore {
		t.Fatalf("CreateAction calls = %d, want %d (refused before minting)", got, createBefore)
	}
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != lost || unansweredExpiry(after) != lost || after.PendingAdvertOutpoint != "" {
		t.Fatalf("object = %s err=%v, want the lost renewal adopted and marked at %d", renewalState(after), err, lost)
	}
}
