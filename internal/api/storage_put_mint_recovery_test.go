package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// A wallet that saves the advert output and then fails building its result
// returns an ordinary error with the call still live. The error alone is not
// a refusal: the node looks for the output with its wallet recovery, adopts
// it as the advert, and the paid upload is answered and kept, with no second
// mint.
func TestStoragePutMintErrorAfterSavedOutputAdoptsIt(t *testing.T) {
	f := newStorageUploadFixture(t)
	f.wallet.failAfterCreate.Store(true)
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 5, "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatal(issued)
	}
	put := storageDirectPut(t, f, issued["uploadURL"].(string), []byte("saved"))
	if put.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s, want 200 with the adopted advert", put.Code, put.Body.String())
	}
	requireStoragePutSuccess(t, put.Body.Bytes())
	objects, _, err := f.store.List("", false, 10)
	if err != nil || len(objects) != 1 || objects[0].AdvertOutpoint == "" {
		t.Fatalf("stored objects = %+v, %v; want the upload kept with its advert", objects, err)
	}
	if calls := f.wallet.createCalls.Load(); calls != 1 {
		t.Fatalf("%d CreateAction calls, want the one mint, adopted", calls)
	}
}

// After a CreateAction error, a recovery lookup that fails keeps the object
// (keep=true) for the reconciliation, which then finds and adopts the output.
func TestStorageMintErrorWithFailedLookupKeepsTheObject(t *testing.T) {
	f, store, advertiser := mintClassifierStore(t)
	obj := putStorageFile(t, store, f.opHex, "text/plain", []byte("lookup fails"), 60)
	f.wallet.failAfterCreate.Store(true)
	gate := storageMintGate(func(context.Context) error {
		f.wallet.failNextList.Store(true) // the lookup after the failed mint
		return nil
	})
	f.wallet.mintGate.Store(&gate)
	keep, err := store.AdvertiseObject(context.Background(), advertiser, obj.ID)
	if err == nil || !keep {
		t.Fatalf("AdvertiseObject = keep %v, %v; want the object kept after a failed lookup", keep, err)
	}
	f.wallet.mintGate.Store(nil)
	if got := waitAdvertised(t, store, advertiser, obj.ID); got.AdvertOutpoint == "" {
		t.Fatalf("reconciliation left %+v unadvertised", got)
	}
	if calls := f.wallet.createCalls.Load(); calls != 1 {
		t.Fatalf("%d CreateAction calls, want the saved output adopted, not minted again", calls)
	}
}

// mintClassifierStore is a store with no advertiser installed (no background
// pass races the call under test) and an advertiser on the fixture's wallet.
func mintClassifierStore(t *testing.T) (*storageUploadFixture, *filestorage.Store, *filestorage.Advertiser) {
	t.Helper()
	f := newStorageUploadFixture(t)
	store, _ := newStorageTestStore(t, nil)
	advertiser := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		_, err := f.eng.Submit(ctx, tagged, engine.SubmitModeHistorical, nil)
		return err
	})
	return f, store, advertiser
}

// The mint classifier keeps the object on each sign of an uncertain outcome
// on its own: a wrapped context error while the caller's context is still
// live, and an opaque error once the caller's context has expired.
func TestStorageMintClassifierKeepsUncertainOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		answer  func(context.Context) error
	}{
		{"wrapped context error, live parent", time.Hour, func(context.Context) error {
			return fmt.Errorf("wallet storage: %w", context.DeadlineExceeded)
		}},
		{"opaque error, expired parent", 100 * time.Millisecond, func(ctx context.Context) error {
			<-ctx.Done()
			return errors.New("wallet is busy")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, store, advertiser := mintClassifierStore(t)
			obj := putStorageFile(t, store, f.opHex, "text/plain", []byte(tc.name), 60)
			gate := storageMintGate(tc.answer)
			f.wallet.mintGate.Store(&gate)
			ctx, cancel := context.WithTimeout(context.Background(), tc.timeout)
			defer cancel()
			keep, err := store.AdvertiseObject(ctx, advertiser, obj.ID)
			if err == nil || !keep {
				t.Fatalf("AdvertiseObject = keep %v, %v; want the object kept", keep, err)
			}
			f.wallet.mintGate.Store(nil)
			waitAdvertised(t, store, advertiser, obj.ID)
		})
	}
}
