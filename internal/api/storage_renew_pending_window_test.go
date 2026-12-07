package api

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// The other lost-answer window: a renewal recorded as pending whose overlay
// submit failed, before the retry pass admits it. A renewal in it is answered
// with that renewal only if it is the request it was made for (same
// requester, same term); any other is a real renewal from the pending
// expiry, and the pending one is admitted with its marker (see
// storage_renew_window_test.go).
//
// The /renew route refuses an object with no current advert before it
// charges (ERR_OLD_ADVERTISEMENT_NOT_FOUND), and a pending renewal has none,
// so these tests call the store as the route's paid handler does; only a
// request that passed that check before another renewal went pending reaches
// this state.

// pendingRenewal fixes a fresh object whose 30-minute renewal by the operator
// failed at submit and is pending. It returns the object as first stored,
// the pending expiry, and a second requester's identity.
func pendingRenewal(t *testing.T, data []byte) (f *storageUploadFixture, before filestorage.Object, lost int64, other string) {
	t.Helper()
	var failSubmit atomic.Bool
	f = newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if failSubmit.Load() {
				return errors.New("submit unavailable")
			}
			return next(ctx, tagged)
		}
	})
	var wallet sdkwallet.Interface
	_, other, wallet = newKeyWallet(t)
	before, _ = uploadStorageObjectAs(t, f, wallet, data, 60)
	failSubmit.Store(true)
	if _, _, _, err := f.store.RenewObjectBy(context.Background(), f.srv.storageInstalled().advertiser, before.ID, "", 30*60); err == nil {
		t.Fatal("renew with failing submit succeeded")
	}
	failSubmit.Store(false)
	lost = before.Expiry + 30*60
	pending, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || pending.PendingAdvertOutpoint == "" || pending.Expiry != lost {
		t.Fatalf("failed submit did not leave the renewal pending: %s ok=%v err=%v", renewalState(pending), ok, err)
	}
	return f, before, lost, other
}

func renewDirect(t *testing.T, f *storageUploadFixture, id, requester string, minutes int64) (prev, expiry int64) {
	t.Helper()
	prev, expiry, _, err := f.store.RenewObjectBy(context.Background(), f.srv.storageInstalled().advertiser, id, requester, minutes*60)
	if err != nil {
		t.Fatal(err)
	}
	return prev, expiry
}

func TestRenewWhilePendingSameTermAnswersPendingRenewalOnce(t *testing.T) {
	f, before, lost, _ := pendingRenewal(t, []byte("pending same term"))
	createBefore, signBefore := f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	prev, expiry := renewDirect(t, f, before.ID, "", 30)
	if prev != before.Expiry || expiry != lost {
		t.Fatalf("same-term retry = %d -> %d, want the pending renewal %d -> %d", prev, expiry, before.Expiry, lost)
	}
	if f.wallet.createCalls.Load() != createBefore || f.wallet.signCalls.Load() != signBefore {
		t.Fatalf("wallet acted for an adopted renewal: create %d sign %d", f.wallet.createCalls.Load(), f.wallet.signCalls.Load())
	}
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != lost || after.PendingAdvertOutpoint != "" || unansweredExpiry(after) != 0 {
		t.Fatalf("object = %s err=%v, want one extension to %d, admitted, no marker", renewalState(after), err, lost)
	}
}

func TestRenewWhilePendingDifferentTermExtendsByNewTerm(t *testing.T) {
	f, before, lost, _ := pendingRenewal(t, []byte("pending different term"))
	createBefore, signBefore := f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	prev, expiry := renewDirect(t, f, before.ID, "", 45)
	if prev != lost || expiry != lost+45*60 {
		t.Fatalf("different-term renew = %d -> %d, want %d -> %d", prev, expiry, lost, lost+45*60)
	}
	if f.wallet.createCalls.Load() != createBefore+1 || f.wallet.signCalls.Load() != signBefore+1 {
		t.Fatalf("wallet calls create %d sign %d, want one real renewal", f.wallet.createCalls.Load(), f.wallet.signCalls.Load())
	}
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != lost+45*60 || after.PendingAdvertOutpoint != "" || unansweredExpiry(after) != lost || unansweredPrev(after) != before.Expiry {
		t.Fatalf("object = %s err=%v, want the pending renewal admitted and marked", renewalState(after), err)
	}
	prev, expiry = renewDirect(t, f, before.ID, "", 30)
	if prev != before.Expiry || expiry != lost {
		t.Fatalf("matching retry = %d -> %d, want %d -> %d", prev, expiry, before.Expiry, lost)
	}
	if f.wallet.createCalls.Load() != createBefore+1 {
		t.Fatalf("matching retry acted on the wallet: create %d", f.wallet.createCalls.Load())
	}
	if cleared, _, _ := f.store.Get(before.ID); unansweredExpiry(cleared) != 0 || cleared.Expiry != lost+45*60 {
		t.Fatalf("after the matching retry = %s, want the marker cleared", renewalState(cleared))
	}
}

func TestRenewWhilePendingOtherIdentityIsRealRenewal(t *testing.T) {
	f, before, lost, other := pendingRenewal(t, []byte("pending other identity"))
	createBefore := f.wallet.createCalls.Load()
	prev, expiry := renewDirect(t, f, before.ID, other, 30)
	if prev != lost || expiry != lost+30*60 {
		t.Fatalf("other identity renew = %d -> %d, want a real extension %d -> %d", prev, expiry, lost, lost+30*60)
	}
	if got := f.wallet.createCalls.Load(); got != createBefore+1 {
		t.Fatalf("CreateAction calls = %d, want %d", got, createBefore+1)
	}
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != lost+30*60 || len(after.UnansweredRenewals) != 1 || after.UnansweredRenewals[0].Uploader != "" || after.UnansweredRenewals[0].Expiry != lost {
		t.Fatalf("object = %s %+v err=%v, want the operator's (not the other identity's) renewal marked", renewalState(after), after.UnansweredRenewals, err)
	}
	prev, expiry = renewDirect(t, f, before.ID, "", 30)
	if prev != before.Expiry || expiry != lost || f.wallet.createCalls.Load() != createBefore+1 {
		t.Fatalf("operator retry = %d -> %d with %d creates, want %d -> %d answered once with no wallet action", prev, expiry, f.wallet.createCalls.Load(), before.Expiry, lost)
	}
}
