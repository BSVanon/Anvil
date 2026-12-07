package api

import (
	"context"
	"testing"
)

// The absolute renewal API (RenewObject) compares the requested term with the
// expiry the lost renewal started from, not the expiry it already moved the
// object to, so the requester's own retry gets its renewal's answer.

// While the renewal is pending (its submit failed), the same requester's
// absolute retry for that expiry adopts it: one answer, no second wallet
// action, no unanswered marker.
func TestRenewObjectAbsoluteRetryWhilePendingAnswersPendingRenewal(t *testing.T) {
	f, before, lost, _ := pendingRenewal(t, []byte("absolute pending retry"))
	createBefore, signBefore := f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	expiry, _, err := f.store.RenewObject(context.Background(), f.srv.storageInstalled().advertiser, before.ID, "", lost)
	if err != nil || expiry != lost {
		t.Fatalf("absolute retry while pending = %d err=%v, want the pending renewal's expiry %d", expiry, err, lost)
	}
	if f.wallet.createCalls.Load() != createBefore || f.wallet.signCalls.Load() != signBefore {
		t.Fatalf("wallet acted for an adopted renewal: create %d sign %d", f.wallet.createCalls.Load(), f.wallet.signCalls.Load())
	}
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != lost || after.PendingAdvertOutpoint != "" || unansweredExpiry(after) != 0 {
		t.Fatalf("object = %s err=%v, want the renewal admitted at %d with no marker", renewalState(after), err, lost)
	}
}

// After the retry pass admitted the lost renewal, the same requester's
// absolute retry for that expiry is answered from the marker, which it
// clears, with no wallet action.
func TestRenewObjectAbsoluteRetryAfterAdmissionAnswersMarker(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("absolute marker retry"))
	admitted := loseRenewal(t, f, f.operator, before, uhrpURL, 30)
	lost := before.Expiry + 30*60
	if admitted.Expiry != lost || unansweredExpiry(admitted) != lost {
		t.Fatalf("setup: object = %s, want the lost renewal admitted and marked at %d", renewalState(admitted), lost)
	}
	createBefore := f.wallet.createCalls.Load()
	expiry, _, err := f.store.RenewObject(context.Background(), f.srv.storageInstalled().advertiser, before.ID, "", lost)
	if err != nil || expiry != lost {
		t.Fatalf("absolute retry after admission = %d err=%v, want the marker's expiry %d", expiry, err, lost)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore {
		t.Fatalf("CreateAction calls = %d, want %d (answered from the marker)", got, createBefore)
	}
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != lost || unansweredExpiry(after) != 0 {
		t.Fatalf("object = %s err=%v, want the marker consumed and expiry %d", renewalState(after), err, lost)
	}
}
