package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// paidAnswerCapture keeps the payment header and answer of the last paid
// request, whatever its status.
type paidAnswerCapture struct {
	base    http.RoundTripper
	mu      sync.Mutex
	payment string
	reply   storageResultReply
}

func (c *paidAnswerCapture) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := c.base.RoundTrip(r)
	if err != nil || r.Header.Get(HeaderBSVPayment) == "" {
		return response, err
	}
	reply, err := readStorageResult(response)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.payment, c.reply = r.Header.Get(HeaderBSVPayment), reply
	c.mu.Unlock()
	response.Body = io.NopCloser(strings.NewReader(reply.body))
	return response, nil
}

// A paid renewal of a live file whose wallet listing returns the file's own
// current advert without its transaction (no BEEF) renews from the BEEF the
// node holds: 200 and the file extended, and the identical payment's retry
// replays that 200. (On 96fc5f14 the lookup was inconclusive after the
// charge: 500, then 400 ERR_INVALID_DERIVATION_PREFIX, payment kept and no
// extension.)
func TestPaidRenewWithCurrentAdvertListedWithoutBEEFRenewsOnce(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	_, before, uhrpURL := paidUpload(t, f, customer, randomBytes(t, 4096))
	if before.AdvertOutpoint == "" {
		t.Fatalf("paid upload has no advert: %+v", before)
	}
	noBEEF := storageListOverride(func(_ context.Context, result *sdkwallet.ListOutputsResult) (*sdkwallet.ListOutputsResult, error) {
		result.BEEF = nil
		return result, nil
	})
	f.wallet.listOverride.Store(&noBEEF)
	capture := &paidAnswerCapture{base: f.client.Transport}
	auth := authhttp.New(customer, authhttp.WithHttpClient(&http.Client{Transport: capture}), authhttp.WithoutLogging())
	renew := fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":30}`, uhrpURL)
	first, err := fetchStorageResult(t, auth, "/renew", renew, "")
	if err != nil || capture.payment == "" {
		t.Fatalf("first paid renew: %v (payment sent: %v)", err, capture.payment != "")
	}
	var answer struct{ NewExpiryTime int64 }
	if first.status != http.StatusOK || json.Unmarshal([]byte(first.body), &answer) != nil || answer.NewExpiryTime != before.Expiry+30*60 {
		// Errorf, not Fatalf: the retry below still reports what a payer
		// who resends the identical payment gets.
		t.Errorf("first paid renew = %d %s, want 200 to %d", first.status, first.body, before.Expiry+30*60)
	}
	after, _, _ := f.store.Get(before.ID)
	if after.Expiry != before.Expiry+30*60 || after.AdvertOutpoint == before.AdvertOutpoint || after.AdvertOutpoint == "" {
		t.Errorf("renewed object = %s, want extended once with a new advert", renewalState(after))
	}

	f.wallet.listOverride.Store(nil)
	payment, firstReply := capture.payment, capture.reply
	retried, err := fetchStorageResult(t, auth, "/renew", renew, payment)
	if err != nil || retried.status != http.StatusOK {
		var refusal codedError
		_ = json.Unmarshal([]byte(retried.body), &refusal)
		t.Fatalf("identical-payment retry = %d %s (%v), want the 200 replayed", retried.status, refusal.Code, err)
	}
	capture.mu.Lock()
	replayed := capture.reply
	capture.mu.Unlock()
	assertStorageReplay(t, replayed, firstReply, err)
	if again, _, _ := f.store.Get(before.ID); again.Expiry != after.Expiry {
		t.Fatalf("the replay extended again: %+v", again)
	}
	if paid := f.wallet.internalized(); len(paid) != 2 {
		t.Fatalf("node wallet internalized %v, want the upload and one renewal", paid)
	}
}

type cancelledLookupKey struct{}

// A renewal whose wallet lookup answers empty after the renewal's context
// ended goes on as in v3.10.2: it spends the current advert and records the
// extension (pending its submit, or admitted), rather than failing with
// nothing extended. (On 936870ab the empty reply was inconclusive in renewal
// mode too: an error and no extension.)
func TestRenewalCancelledDuringEmptyLookupRecordsItsExtension(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, _ := uploadStorageObject(t, f, []byte("renewal cancelled during its lookup"))
	if before.AdvertOutpoint == "" {
		t.Fatalf("listed upload has no advert: %s", renewalState(before))
	}
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), cancelledLookupKey{}, true))
	defer cancel()
	emptyAfterCancel := storageListOverride(func(lookup context.Context, result *sdkwallet.ListOutputsResult) (*sdkwallet.ListOutputsResult, error) {
		if lookup.Value(cancelledLookupKey{}) != nil && lookup.Err() == nil {
			cancel()
			result.Outputs = nil
		}
		return result, nil
	})
	f.wallet.listOverride.Store(&emptyAfterCancel)
	_, _, _, err := f.store.RenewObjectBy(ctx, f.srv.storageInstalled().advertiser, before.ID, "", 30*60)
	after, _, _ := f.store.Get(before.ID)
	want := before.Expiry + 30*60
	if after.Expiry != want && (after.PendingAdvertOutpoint == "" || after.PendingAdvertExpiry != want) {
		t.Fatalf("cancelled renewal (%v) left %s, want its +30 min recorded", err, renewalState(after))
	}
	t.Logf("cancelled renewal: err=%v, object %s", err, renewalState(after))
}
