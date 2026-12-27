package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// On a node that does not list, a renewal of a file with advert state from
// when the node listed is refused before any charge (409
// ERR_RENEWAL_NEEDS_LISTING); a file never listed renews as before; once the
// node lists again the file renews from its advert chain.

// statusLog records the status of every response a client receives.
type statusLog struct {
	base     http.RoundTripper
	mu       sync.Mutex
	statuses []int
}

func (l *statusLog) RoundTrip(r *http.Request) (*http.Response, error) {
	response, err := l.base.RoundTrip(r)
	if err == nil {
		l.mu.Lock()
		l.statuses = append(l.statuses, response.StatusCode)
		l.mu.Unlock()
	}
	return response, err
}

func (l *statusLog) saw(status int) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range l.statuses {
		if s == status {
			return true
		}
	}
	return false
}

// renewRefusedForListing posts /renew as caller and checks the answer is the
// 409 refusal, with no 402 challenge on the way.
func renewRefusedForListing(t *testing.T, f *storageUploadFixture, caller sdkwallet.Interface, uhrpURL string, minutes int) {
	t.Helper()
	log := &statusLog{base: f.client.Transport}
	auth := authhttp.New(caller, authhttp.WithHttpClient(&http.Client{Transport: log}), authhttp.WithoutLogging())
	reply, err := fetchStorageResult(t, auth, "/renew", fmt.Sprintf(`{"uhrpUrl":%q,"additionalMinutes":%d}`, uhrpURL, minutes), "")
	if err != nil || reply.status != http.StatusConflict || !strings.Contains(reply.body, `"code":"ERR_RENEWAL_NEEDS_LISTING"`) {
		t.Fatalf("renew of a listing-era file while unlisted = %d %s (%v), want 409 ERR_RENEWAL_NEEDS_LISTING", reply.status, reply.body, err)
	}
	if log.saw(http.StatusPaymentRequired) {
		t.Fatal("the refused renewal was offered a 402 payment challenge")
	}
}

// (a, c) A paid node that stops listing refuses the customer's renewal of a
// file it advertised, before any 402, and changes nothing; a file stored
// while it does not list renews on the same node; once it lists again the
// first file renews by spending its advert. (On 936870ab the unpaid renewal
// was challenged and the paid one extended the term with no advert.)
func TestStorageUnlistedRefusesListingEraRenewalBeforeCharge(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	up, before, uhrpURL := paidUpload(t, f, customer, randomBytes(t, 4096))
	if before.AdvertOutpoint == "" {
		t.Fatalf("paid upload has no advert: %s", renewalState(before))
	}
	f.store.SetListing(false) // what a restart with listing off decides
	var charges atomic.Int64
	f.srv.beforeStorageCharge = func() { charges.Add(1) }
	paid, creates, signs := len(f.wallet.internalized()), f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	renewRefusedForListing(t, f, customer, uhrpURL, 30)
	after, _, _ := f.store.Get(before.ID)
	if after.Expiry != before.Expiry || after.AdvertOutpoint != before.AdvertOutpoint || after.PendingAdvertOutpoint != "" ||
		after.PendingRenewalUploader != before.PendingRenewalUploader || len(after.UnansweredRenewals) != 0 {
		t.Fatalf("refused renewal changed the object: %s, was %s", renewalState(after), renewalState(before))
	}
	if charges.Load() != 0 || len(f.wallet.internalized()) != paid || f.wallet.createCalls.Load() != creates || f.wallet.signCalls.Load() != signs {
		t.Fatalf("refused renewal charged %d (payments %d -> %d) or acted (creates %d -> %d, signs %d -> %d)",
			charges.Load(), paid, len(f.wallet.internalized()), creates, f.wallet.createCalls.Load(), signs, f.wallet.signCalls.Load())
	}

	// (c) A file stored while the node does not list renews as before.
	published, err := up.PublishFile(context.Background(), sdkstorage.UploadableFile{Data: randomBytes(t, 4096), Type: "application/octet-stream"}, 43200)
	if err != nil {
		t.Fatal(err)
	}
	if renewed, err := up.RenewFile(context.Background(), published.UhrpURL, 30); err != nil || renewed.Status != "success" {
		t.Fatalf("renewal of a never-listed file = %+v, %v", renewed, err)
	}

	// Listing back on: the renewal spends the advert as on v3.10.2.
	f.store.SetListing(true)
	renewed, err := up.RenewFile(context.Background(), uhrpURL, 30)
	if err != nil || renewed.PrevExpiryTime != before.Expiry || renewed.NewExpiryTime != before.Expiry+30*60 {
		t.Fatalf("renewal once listing is back = %+v, %v", renewed, err)
	}
	if again, _, _ := f.store.Get(before.ID); again.Expiry != before.Expiry+30*60 || again.AdvertOutpoint == before.AdvertOutpoint || again.AdvertOutpoint == "" {
		t.Fatalf("renewed object = %s, want a new advert spending the old one", renewalState(again))
	}
}

// (b) The operator's renewal of a listing-era file on a node that does not
// list is refused too, through the store's own renewals and through /renew,
// and changes nothing. (On 936870ab both extended the term with no advert.)
func TestStorageUnlistedRefusesOperatorRenewalOfListingEraFile(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("advertised, then unlisted, operator renewal"))
	if before.AdvertOutpoint == "" {
		t.Fatalf("listed upload has no advert: %s", renewalState(before))
	}
	restartStorageServer(t, f, true)
	creates := f.wallet.createCalls.Load()
	_, _, keep, err := f.store.RenewObjectBy(context.Background(), f.srv.storageInstalled().advertiser, before.ID, "", 30*60)
	if !errors.Is(err, filestorage.ErrRenewalNeedsListing) || !keep {
		t.Fatalf("store renewal = keep %v, %v; want ErrRenewalNeedsListing with the object kept", keep, err)
	}
	if _, _, err := f.store.RenewObject(context.Background(), f.srv.storageInstalled().advertiser, before.ID, "", before.Expiry+60*60); !errors.Is(err, filestorage.ErrRenewalNeedsListing) {
		t.Fatalf("store absolute renewal = %v, want ErrRenewalNeedsListing", err)
	}
	renewRefusedForListing(t, f, f.operator, uhrpURL, 30)
	after, _, _ := f.store.Get(before.ID)
	if after.Expiry != before.Expiry || after.AdvertOutpoint != before.AdvertOutpoint || after.PendingAdvertOutpoint != "" || f.wallet.createCalls.Load() != creates {
		t.Fatalf("refused operator renewals changed the object: %s, creates %d -> %d", renewalState(after), creates, f.wallet.createCalls.Load())
	}
	if uhrpLookupCount(t, f, uhrpURL) != 1 {
		t.Fatal("the old advert left the overlay")
	}
}

// (d) The final review's sequence: a listed renewal signs successor B of
// advert A and its answer is lost; the node stops listing while B is not
// visible in the wallet. The paid renewal then is refused before any charge
// and the term stays at A's, so once B is visible and the node lists again a
// renewal recovers B and extends from it. (On 936870ab the unlisted renewal
// extended the term past B's expiry, so B was never recognised and the next
// listed renewal spent A again and failed after its charge.)
func TestStorageUnlistedRefusalKeepsLostSuccessorRecoverable(t *testing.T) {
	f := newPaidStorageFixture(t, paidStorageRate)
	customer := payingClient(t, brc105BuiltValid)
	up, before, uhrpURL := paidUpload(t, f, customer, randomBytes(t, 4096))
	if before.AdvertOutpoint == "" {
		t.Fatalf("paid upload has no advert: %s", renewalState(before))
	}
	// The wallet lists only A: B, once signed, is not visible (as with its
	// transaction missing or the public URL changed for a while).
	onlyA := storageListOverride(func(_ context.Context, result *sdkwallet.ListOutputsResult) (*sdkwallet.ListOutputsResult, error) {
		kept := result.Outputs[:0]
		for _, output := range result.Outputs {
			if output.Outpoint.String() == before.AdvertOutpoint {
				kept = append(kept, output)
			}
		}
		result.Outputs = kept
		return result, nil
	})
	f.wallet.listOverride.Store(&onlyA)
	signs := f.wallet.signCalls.Load()
	f.wallet.dropSignResult.Store(true)
	if _, err := up.RenewFile(context.Background(), uhrpURL, 30); err == nil {
		t.Fatal("the renewal whose wallet answer was lost succeeded")
	}
	f.wallet.dropSignResult.Store(false)
	if f.wallet.signCalls.Load() != signs+1 {
		t.Fatalf("sign calls %d -> %d, want successor B signed once", signs, f.wallet.signCalls.Load())
	}
	f.store.SetListing(false)
	renewRefusedForListing(t, f, customer, uhrpURL, 60)
	if off, _, _ := f.store.Get(before.ID); off.Expiry != before.Expiry {
		t.Fatalf("the refused renewal moved the term: %s, was %s", renewalState(off), renewalState(before))
	}

	f.wallet.listOverride.Store(nil)
	f.store.SetListing(true)
	renewed, err := up.RenewFile(context.Background(), uhrpURL, 45)
	b := before.Expiry + 30*60
	if err != nil || renewed.PrevExpiryTime != b || renewed.NewExpiryTime != b+45*60 {
		t.Fatalf("renewal once listing is back = %+v, %v; want B recovered at %d and extended to %d", renewed, err, b, b+45*60)
	}
	after, _, _ := f.store.Get(before.ID)
	if after.Expiry != b+45*60 || after.AdvertOutpoint == "" || after.AdvertOutpoint == before.AdvertOutpoint || after.PendingAdvertOutpoint != "" {
		t.Fatalf("object after the listed renewal = %s", renewalState(after))
	}
}

// The retry an unanswered-renewal marker was made for is still answered on a
// node that stopped listing, ahead of the refusal; any other renewal of the
// file is refused and leaves the marker.
func TestStorageUnlistedStillAnswersALostRenewalRetry(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("lost renewal, then unlisted"))
	marked := loseRenewal(t, f, f.operator, before, uhrpURL, 30)
	f.store.SetListing(false)
	renewRefusedForListing(t, f, f.operator, uhrpURL, 45)
	status, answer := renewAs(t, f, f.operator, uhrpURL, 30)
	if status != http.StatusOK || answer["prevExpiryTime"] != float64(before.Expiry) || answer["newExpiryTime"] != float64(marked.Expiry) {
		t.Fatalf("matching retry = %d %#v, want the lost renewal's %d -> %d", status, answer, before.Expiry, marked.Expiry)
	}
	if after, _, _ := f.store.Get(before.ID); after.Expiry != marked.Expiry || unansweredExpiry(after) != 0 {
		t.Fatalf("object after the answered retry = %s, want the marker cleared and the term unchanged", renewalState(after))
	}
}
