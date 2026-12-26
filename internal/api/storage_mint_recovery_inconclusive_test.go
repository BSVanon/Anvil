package api

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// afterTheFirstLookup runs answer on every advert listing but the first: the
// first is the recovery AdvertiseObject runs before it mints.
func afterTheFirstLookup(answer storageListOverride) *storageListOverride {
	var calls atomic.Int64
	override := storageListOverride(func(ctx context.Context, result *sdkwallet.ListOutputsResult) (*sdkwallet.ListOutputsResult, error) {
		if calls.Add(1) == 1 {
			return result, nil
		}
		return answer(ctx, result)
	})
	return &override
}

// A wallet that saved the advert output and then failed has a tagged,
// spendable output whose transaction the recovery lookup cannot read: its
// BEEF is undecodable, or holds another transaction. The lookup is then
// inconclusive and the paid object is kept (keep=true), not deleted as if no
// advert existed. Reconciliation adopts the output once the wallet answers
// properly, with no second mint.
func TestStorageMintRecoveryKeepsObjectWhenTaggedOutputIsUnreadable(t *testing.T) {
	for _, tc := range []struct {
		name string
		beef func(t *testing.T) []byte
	}{
		{"undecodable BEEF", func(*testing.T) []byte { return []byte{0x01} }},
		{"no BEEF", func(*testing.T) []byte { return nil }},
		{"BEEF without the output's transaction", func(t *testing.T) []byte {
			body, err := testTransactionBEEF(overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}, Satoshis: 1}))
			if err != nil {
				t.Fatal(err)
			}
			return body
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, store, advertiser := mintClassifierStore(t)
			obj := putStorageFile(t, store, f.opHex, "text/plain", []byte(tc.name), 60)
			f.wallet.failAfterCreate.Store(true)
			f.wallet.listOverride.Store(afterTheFirstLookup(func(_ context.Context, result *sdkwallet.ListOutputsResult) (*sdkwallet.ListOutputsResult, error) {
				result.BEEF = tc.beef(t)
				return result, nil
			}))
			keep, err := store.AdvertiseObject(context.Background(), advertiser, obj.ID)
			if err == nil || !keep {
				t.Fatalf("AdvertiseObject = keep %v, %v; want the object kept", keep, err)
			}
			if _, found, getErr := store.Get(obj.ID); getErr != nil || !found {
				t.Fatalf("the paid object is gone: found=%v err=%v", found, getErr)
			}
			f.wallet.listOverride.Store(nil)
			if got := waitAdvertised(t, store, advertiser, obj.ID); got.AdvertOutpoint == "" {
				t.Fatalf("reconciliation left %+v unadvertised", got)
			}
			if calls := f.wallet.createCalls.Load(); calls != 1 {
				t.Fatalf("%d CreateAction calls, want the saved output adopted, not minted again", calls)
			}
		})
	}
}

// A wallet that answers the recovery lookup with an empty success after the
// call's context ended may have cut the listing short. That is not a
// conclusive miss: the object is kept.
func TestStorageMintRecoveryKeepsObjectOnEmptyListAfterContextEnds(t *testing.T) {
	f, store, advertiser := mintClassifierStore(t)
	obj := putStorageFile(t, store, f.opHex, "text/plain", []byte("empty after the deadline"), 60)
	f.wallet.failAfterCreate.Store(true)
	f.wallet.listOverride.Store(afterTheFirstLookup(func(ctx context.Context, _ *sdkwallet.ListOutputsResult) (*sdkwallet.ListOutputsResult, error) {
		<-ctx.Done()
		return &sdkwallet.ListOutputsResult{}, nil
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	keep, err := store.AdvertiseObject(ctx, advertiser, obj.ID)
	if err == nil || !keep {
		t.Fatalf("AdvertiseObject = keep %v, %v; want the object kept", keep, err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v does not carry the expired context", err)
	}
	f.wallet.listOverride.Store(nil)
	waitAdvertised(t, store, advertiser, obj.ID)
	if calls := f.wallet.createCalls.Load(); calls != 1 {
		t.Fatalf("%d CreateAction calls, want the saved output adopted, not minted again", calls)
	}
}

// A tagged output that decodes but names another object (here a different
// public URL) is a genuine non-match: the lookup still answers "not found"
// and a definitive mint refusal still deletes the object, as before.
func TestStorageMintRecoveryStillMissesOnDecodedNonMatch(t *testing.T) {
	f, store, advertiser := mintClassifierStore(t)
	obj := putStorageFile(t, store, f.opHex, "text/plain", []byte("another advert"), 60)
	f.wallet.failAfterCreate.Store(true)
	if _, _, err := advertiser.Mint(context.Background(), mustGetObject(t, store, obj.ID)); err == nil {
		t.Fatal("the first mint did not fail after saving its output")
	}
	other := filestorage.NewAdvertiser(f.wallet, "https://other.invalid", func(context.Context, overlay.TaggedBEEF) error { return nil })
	gate := storageMintGate(func(context.Context) error { return errors.New("wallet refused") })
	f.wallet.mintGate.Store(&gate)
	keep, err := store.AdvertiseObject(context.Background(), other, obj.ID)
	if err == nil || keep {
		t.Fatalf("AdvertiseObject = keep %v, %v; want a refusal that does not keep the object", keep, err)
	}
}

func mustGetObject(t *testing.T, store *filestorage.Store, id string) filestorage.Object {
	t.Helper()
	obj, found, err := store.Get(id)
	if err != nil || !found {
		t.Fatalf("object %s: found=%v err=%v", id, found, err)
	}
	return obj
}
