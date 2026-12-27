package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// failingWalletLists makes every advert-basket listing fail.
func failingWalletLists(f *storageUploadFixture) {
	fail := storageListOverride(func(context.Context, *sdkwallet.ListOutputsResult) (*sdkwallet.ListOutputsResult, error) {
		return nil, errors.New("wallet listing unavailable")
	})
	f.wallet.listOverride.Store(&fail)
}

// An unlisted node does not read the wallet for a new upload or pull, so a
// failing wallet listing does not turn a stored file into a 500.
func TestStorageUnlistedUploadAndPullIgnoreAFailingWalletRead(t *testing.T) {
	f := newUnlistedStorageFixture(t)
	data := []byte("stored while the wallet cannot list")
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{"fileSize": len(data), "retentionPeriod": 60})
	uploadURL, _ := issued["uploadURL"].(string)
	if status != http.StatusOK || uploadURL == "" {
		t.Fatalf("upload issue = %d %#v", status, issued)
	}
	failingWalletLists(f)
	if put := storageDirectPut(t, f, uploadURL, data); put.Code != http.StatusOK {
		t.Fatalf("PUT with a failing wallet read = %d %s", put.Code, put.Body.String())
	}
	pulled := []byte("pulled while the wallet cannot list")
	hash := sha256.Sum256(pulled)
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
		return pullResponse(http.StatusOK, pulled, int64(len(pulled))), nil
	}))
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
		"sourceURL": "https://public.example/content", "sha256": hex.EncodeToString(hash[:]), "retentionPeriod": 60,
	})
	if status != http.StatusOK || answer["status"] != "success" {
		t.Fatalf("pull with a failing wallet read = %d %#v", status, answer)
	}
	if st := f.store.Status(); st.FileCount != 2 || f.wallet.createCalls.Load() != 0 {
		t.Fatalf("stored %d files, %d mints; want both kept and none minted", st.FileCount, f.wallet.createCalls.Load())
	}
}

// An unlisted paid renewal's identical-payment retry replays the same 200,
// and the renewal is reported (and applied) once.
func TestStorageUnlistedPaidRenewReplaysOnce(t *testing.T) {
	f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(cfg *ServerConfig) { cfg.StorageUnlisted = true })
	customer := payingClient(t, brc105BuiltValid)
	_, before, uhrpURL := paidUpload(t, f, customer, randomBytes(t, 4096))
	var renewed atomic.Int64
	f.store.SetSidecarEvents(filestorage.EventHooks{Renewed: func(string, int64, int64) { renewed.Add(1) }})
	capture := &paidAnswerCapture{base: f.client.Transport}
	auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":30}`, uhrpURL)
	if first, err := fetchStorageResult(t, auth, "/renew", renew, ""); err != nil || first.status != http.StatusOK {
		t.Fatalf("first paid renew = %d %s (%v)", first.status, first.body, err)
	}
	capture.mu.Lock()
	payment, firstReply := capture.payment, capture.reply
	capture.mu.Unlock()
	_, err := fetchStorageResult(t, auth, "/renew", renew, payment)
	capture.mu.Lock()
	replayed := capture.reply
	capture.mu.Unlock()
	assertStorageReplay(t, replayed, firstReply, err)
	after, _, _ := f.store.Get(before.ID)
	if after.Expiry != before.Expiry+30*60 || renewed.Load() != 1 || len(f.wallet.internalized()) != 2 || f.wallet.createCalls.Load() != 0 {
		t.Fatalf("expiry %d (want %d), renewed events %d, payments %d, mints %d",
			after.Expiry, before.Expiry+30*60, renewed.Load(), len(f.wallet.internalized()), f.wallet.createCalls.Load())
	}
}

// A file stored while listing and never advertised is not minted when the
// node restarts unlisted: listing is off before the advertiser starts the
// retry pass.
func TestStorageRestartUnlistedDoesNotMintAListingEraFile(t *testing.T) {
	f := newStorageUploadFixture(t)
	f.store.SetAdvertiser(nil) // its mint never ran, as when one failed
	obj := putStorageFile(t, f.store, "", "text/plain", []byte("stored while listing, never advertised"), 60)
	lists := f.wallet.listCalls.Load()
	restartStorageServer(t, f, true)
	waitStorage(t, func() bool { return f.wallet.listCalls.Load() > lists }) // the pass ran its recovery
	for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if got, _, _ := f.store.Get(obj.ID); got.AdvertOutpoint != "" || got.PendingAdvertOutpoint != "" || f.wallet.createCalls.Load() != 0 {
			t.Fatalf("restart unlisted minted: %+v creates=%d", got, f.wallet.createCalls.Load())
		}
	}
}

// The paid path: a file advertised while listing, renewed for payment once
// the node no longer lists, is refused before any charge and keeps its old
// advert and term unchanged (ERR_RENEWAL_NEEDS_LISTING).
func TestPaidRenewAfterListingStopsKeepsOldAdvert(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	up, before, uhrpURL := paidUpload(t, f, customer, randomBytes(t, 4096))
	if before.AdvertOutpoint == "" {
		t.Fatalf("paid upload has no advert: %+v", before)
	}
	f.store.SetListing(false) // what a restart with listing off decides
	mints, paid := f.wallet.createCalls.Load(), len(f.wallet.internalized())
	if renewed, err := up.RenewFile(context.Background(), uhrpURL, 43200); err == nil || !strings.Contains(err.Error(), "409") {
		t.Fatalf("RenewFile = %+v, %v; want the 409 refusal", renewed, err)
	}
	after, _, _ := f.store.Get(before.ID)
	if after.Expiry != before.Expiry || after.AdvertOutpoint != before.AdvertOutpoint || f.wallet.createCalls.Load() != mints || len(f.wallet.internalized()) != paid {
		t.Fatalf("refused object = %s, mints %d -> %d, payments %d -> %d", renewalState(after), mints, f.wallet.createCalls.Load(), paid, len(f.wallet.internalized()))
	}
	if uhrpLookupCount(t, f, uhrpURL) != 1 {
		t.Fatal("the old advert left the overlay")
	}
}

// listing on GET /admin/storage means the node will advertise: it lists and
// has an advertiser. Without the overlay submit path it reports false.
func TestAdminStorageListingNeedsAnAdvertiser(t *testing.T) {
	f := newStorageUploadFixtureWithServer(t, nil, nil, func(cfg *ServerConfig) { cfg.StorageSubmit = nil })
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodGet, "/admin/storage", nil)
	if status != http.StatusOK || answer["listing"] != false {
		t.Fatalf("/admin/storage without an advertiser = %d %#v", status, answer)
	}
}

// An unlisted paid renewal of a file with no advert does not read the wallet:
// with every advert listing failing, the first request extends the file once
// and answers 200, and the identical-payment retry replays that 200.
func TestStorageUnlistedPaidRenewIgnoresAFailingWalletRead(t *testing.T) {
	f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(cfg *ServerConfig) { cfg.StorageUnlisted = true })
	customer := payingClient(t, brc105BuiltValid)
	_, before, uhrpURL := paidUpload(t, f, customer, randomBytes(t, 4096))
	if before.AdvertOutpoint != "" || before.PendingAdvertOutpoint != "" {
		t.Fatalf("unlisted paid upload has an advert: %s", renewalState(before))
	}
	var renewed atomic.Int64
	f.store.SetSidecarEvents(filestorage.EventHooks{Renewed: func(string, int64, int64) { renewed.Add(1) }})
	failingWalletLists(f)
	capture := &paidAnswerCapture{base: f.client.Transport}
	auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":30}`, uhrpURL)
	if first, err := fetchStorageResult(t, auth, "/renew", renew, ""); err != nil || first.status != http.StatusOK {
		t.Errorf("first paid renew with a failing wallet read = %d %s (%v)", first.status, first.body, err)
	}
	capture.mu.Lock()
	payment, firstReply := capture.payment, capture.reply
	capture.mu.Unlock()
	_, err := fetchStorageResult(t, auth, "/renew", renew, payment)
	capture.mu.Lock()
	replayed := capture.reply
	capture.mu.Unlock()
	if firstReply.status != http.StatusOK || replayed.status != http.StatusOK {
		t.Fatalf("paid renew = %d, identical-payment retry = %d %s", firstReply.status, replayed.status, replayed.body)
	}
	assertStorageReplay(t, replayed, firstReply, err)
	after, _, _ := f.store.Get(before.ID)
	if after.Expiry != before.Expiry+30*60 || renewed.Load() != 1 || f.wallet.createCalls.Load() != 0 ||
		after.AdvertOutpoint != "" || after.PendingAdvertOutpoint != "" {
		t.Fatalf("expiry %d (want %d), renewed events %d, mints %d, object %s",
			after.Expiry, before.Expiry+30*60, renewed.Load(), f.wallet.createCalls.Load(), renewalState(after))
	}
}
