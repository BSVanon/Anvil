package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/overlay"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// The /renew route's refusals that come before any charge, and its priced
// answer inside the lost-result window.

// newPaidStorageFixtureWrapped is newPaidStorageFixture with a submit wrapper.
func newPaidStorageFixtureWrapped(t *testing.T, wrap func(filestorage.SubmitAdvert) filestorage.SubmitAdvert) *storageUploadFixture {
	t.Helper()
	floor := int(filestorage.AdvertFeeFloor("https://storage.invalid"))
	return newStorageUploadFixtureWithServer(t, wrap,
		func(o *filestorage.Options) { o.PricePerGBMonthSats = paidStorageRate },
		func(cfg *ServerConfig) {
			cfg.DataDir = t.TempDir()
			cfg.PayeeScriptHex = testPayeeScript(t)
			cfg.EndpointPrices = map[string]int{"/upload": floor, "/renew": floor}
			*cfg = withEarnings(t, *cfg)
		})
}

// renewFetch posts /renew as caller and returns the status, headers and body.
func renewFetch(t *testing.T, f *storageUploadFixture, caller sdkwallet.Interface, uhrpURL string, minutes int) (int, http.Header, map[string]any) {
	t.Helper()
	body, _ := json.Marshal(map[string]any{"uhrpUrl": uhrpURL, "additionalMinutes": minutes})
	response, err := authhttp.New(caller, authhttp.WithHttpClient(f.client), authhttp.WithoutLogging()).Fetch(
		context.Background(), "https://storage.invalid/renew", &authhttp.SimplifiedFetchRequestOptions{
			Method: http.MethodPost, Headers: map[string]string{"Content-Type": "application/json"}, Body: body,
		})
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	var answer map[string]any
	_ = json.Unmarshal(raw, &answer)
	return response.StatusCode, response.Header, answer
}

// paidUpload stores data for client at the paid rate through the stock
// uploader and returns the object and its URL.
func paidUpload(t *testing.T, f *storageUploadFixture, client sdkwallet.Interface, data []byte) (*sdkstorage.Uploader, filestorage.Object, string) {
	t.Helper()
	up := stockStorageUploader(t, f, client)
	published, err := up.PublishFile(context.Background(), sdkstorage.UploadableFile{Data: data, Type: "application/octet-stream"}, 43200)
	if err != nil {
		t.Fatal(err)
	}
	objects, _, _ := f.store.List("", false, 10)
	if len(objects) != 1 {
		t.Fatalf("stored objects = %+v", objects)
	}
	return up, objects[0], published.UhrpURL
}

// A renewal that finds the object's advert lock held answers a retryable 503
// before it charges: nothing is internalized and the wallet does not act.
func TestRenewWhileAdvertLockHeldIsRetryableAndUncharged(t *testing.T) {
	var block atomic.Bool
	entered, release := make(chan struct{}, 1), make(chan struct{})
	f := newPaidStorageFixtureWrapped(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if block.CompareAndSwap(true, false) {
				entered <- struct{}{}
				<-release
			}
			return next(ctx, tagged)
		}
	})
	client := payingClient(t, brc105BuiltValid)
	_, before, uhrpURL := paidUpload(t, f, client, randomBytes(t, 4096))
	block.Store(true)
	done := make(chan int, 1)
	go func() {
		status, _ := renewAs(t, f, f.operator, uhrpURL, 30)
		done <- status
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the operator renewal never reached submit")
	}
	paidBefore, createBefore := len(f.wallet.internalized()), f.wallet.createCalls.Load()
	status, _, answer := renewFetch(t, f, client, uhrpURL, 43200)
	close(release)
	if status != http.StatusServiceUnavailable || answer["code"] != "ERR_STORAGE_BUSY" {
		t.Fatalf("renew with the lock held = %d %#v, want a retryable 503 ERR_STORAGE_BUSY", status, answer)
	}
	if got := len(f.wallet.internalized()); got != paidBefore || f.wallet.createCalls.Load() != createBefore {
		t.Fatalf("a refused renewal charged or acted: internalized %d (was %d), creates %d (was %d)", got, paidBefore, f.wallet.createCalls.Load(), createBefore)
	}
	if got := <-done; got != http.StatusOK {
		t.Fatalf("the operator renewal = %d", got)
	}
	if after, _, _ := f.store.Get(before.ID); after.Expiry != before.Expiry+30*60 {
		t.Fatalf("expiry = %d, want only the operator's renewal %d", after.Expiry, before.Expiry+30*60)
	}
}

// While a renewal is pending after a failed submit the object has no current
// advert: the route answers a retryable 503 before charging, not a 404.
func TestRenewWhileRenewalPendingIsRetryableAndUncharged(t *testing.T) {
	var failSubmit atomic.Bool
	f := newPaidStorageFixtureWrapped(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if failSubmit.Load() {
				return errors.New("submit unavailable")
			}
			return next(ctx, tagged)
		}
	})
	client := payingClient(t, brc105BuiltValid)
	_, before, uhrpURL := paidUpload(t, f, client, randomBytes(t, 4096))
	failSubmit.Store(true)
	if status, _ := renewAs(t, f, f.operator, uhrpURL, 30); status != http.StatusInternalServerError {
		t.Fatalf("operator renew with failing submit = %d", status)
	}
	failSubmit.Store(false)
	if pending, _, _ := f.store.Get(before.ID); pending.PendingAdvertOutpoint == "" {
		t.Fatalf("renewal not pending: %s", renewalState(pending))
	}
	paidBefore, createBefore := len(f.wallet.internalized()), f.wallet.createCalls.Load()
	status, _, answer := renewFetch(t, f, client, uhrpURL, 43200)
	if status != http.StatusServiceUnavailable || answer["code"] != "ERR_RENEWAL_PENDING" {
		t.Fatalf("renew while pending = %d %#v, want a retryable 503 ERR_RENEWAL_PENDING", status, answer)
	}
	if got := len(f.wallet.internalized()); got != paidBefore || f.wallet.createCalls.Load() != createBefore {
		t.Fatalf("a refused renewal charged or acted: internalized %d (was %d)", got, paidBefore)
	}
	// The retry pass admits it, and the retry then renews for real.
	runAdvertRetryPass(t, f)
	if status, _, answer = renewFetch(t, f, client, uhrpURL, 43200); status != http.StatusOK {
		t.Fatalf("renew after the pass = %d %#v", status, answer)
	}
}

// A customer's paid renewal whose result was lost, then a paid renewal of
// another term inside the window, through the stock client: the second pays
// its own price once and extends from the recovered expiry; the lost one's
// extension is kept, not answered in its place.
func TestPaidRenewDifferentTermInsideWindowChargesOnceAndExtendsOnce(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	client := payingClient(t, brc105BuiltValid)
	up, before, uhrpURL := paidUpload(t, f, client, randomBytes(t, 4096))
	lostPrice, newPrice := quotedPrice(t, f, before.Size, 43200), quotedPrice(t, f, before.Size, 86400)
	f.wallet.dropSignResult.Store(true)
	if _, err := up.RenewFile(context.Background(), uhrpURL, 43200); err == nil {
		t.Fatal("renewal with a dropped result succeeded")
	}
	lost := before.Expiry + 43200*60
	if unchanged, _, _ := f.store.Get(before.ID); unchanged.Expiry != before.Expiry {
		t.Fatalf("lost renewal moved the object: %s", renewalState(unchanged))
	}
	renewed, err := up.RenewFile(context.Background(), uhrpURL, 86400)
	if err != nil || renewed.Amount != newPrice || renewed.PrevExpiryTime != lost || renewed.NewExpiryTime != lost+86400*60 {
		t.Fatalf("RenewFile = %+v, %v; want %d -> %d for %d", renewed, err, lost, lost+86400*60, newPrice)
	}
	paid := f.wallet.internalized()
	if len(paid) != 3 || paid[1] != uint64(lostPrice) || paid[2] != uint64(newPrice) {
		t.Fatalf("node wallet internalized %v, want the upload, the lost renewal's %d and one %d", paid, lostPrice, newPrice)
	}
	after, _, err := f.store.Get(before.ID)
	if err != nil || after.Expiry != lost+86400*60 || unansweredExpiry(after) != lost {
		t.Fatalf("object = %s err=%v, want one extension each, the lost one marked", renewalState(after), err)
	}
}

// The refusal carries Retry-After. (A BRC-31 client library surfaces only the
// x-bsv headers of an authenticated answer, so the header is checked on the
// writer and the status and code through the route above.)
func TestWriteRenewRetryCarriesRetryAfter(t *testing.T) {
	w := httptest.NewRecorder()
	writeRenewRetry(w, "60", "ERR_RENEWAL_PENDING", "later")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "60" {
		t.Fatalf("refusal = %d %v", w.Code, w.Header())
	}
}
