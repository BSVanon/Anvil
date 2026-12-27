package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
)

// A node that does not list its files (ServerConfig.StorageUnlisted) stores
// and serves them with no UHRP advert; one that stops listing still revokes
// the adverts it made, and one that starts listing advertises what it holds.

func newUnlistedStorageFixture(t *testing.T) *storageUploadFixture {
	return newStorageUploadFixtureWithServer(t, nil, nil, func(cfg *ServerConfig) { cfg.StorageUnlisted = true })
}

// fixtureSubmit is the fixture's overlay submit, recording each STEAK.
func fixtureSubmit(f *storageUploadFixture) filestorage.SubmitAdvert {
	return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		steak, err := f.eng.Submit(ctx, tagged, engine.SubmitModeHistorical, nil)
		if err == nil {
			f.mu.Lock()
			f.steaks = append(f.steaks, steak)
			f.mu.Unlock()
		}
		return err
	}
}

// restartStorageServer reopens the fixture's store and serves it from a new
// server, listing or not, with the same wallet, operator and overlay.
func restartStorageServer(t *testing.T, f *storageUploadFixture, unlisted bool) {
	t.Helper()
	opts := f.store.Options()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err := filestorage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := NewServer(ServerConfig{
		Wallet: f.wallet, IdentityPub: f.nodeHex, PublicURL: "https://storage.invalid",
		Admin:         AdminConfig{OperatorKeys: []string{f.opHex}, Mode: "standard"},
		StorageSubmit: fixtureSubmit(f), StorageUnlisted: unlisted,
	})
	t.Cleanup(srv.Close)
	srv.SetStorage(store, store.Options())
	f.srv, f.store = srv, store
	f.client = &http.Client{Transport: adminHandlerTransport{handler: srv.Handler()}}
}

func uhrpLookupCount(t *testing.T, f *storageUploadFixture, uhrpURL string) int {
	t.Helper()
	query, _ := json.Marshal(topics.UHRPLookupQuery{UhrpUrl: uhrpURL})
	answer, err := f.eng.Lookup(context.Background(), &lookup.LookupQuestion{Service: topics.UHRPLookupServiceName, Query: query})
	if err != nil {
		t.Fatal(err)
	}
	return len(answer.Outputs)
}

func TestStorageUnlistedUploadAndPullStoreAndServeWithNoAdvert(t *testing.T) {
	f := newUnlistedStorageFixture(t)
	content := []byte("stored and served, never listed")
	obj, uhrpURL := uploadStorageObject(t, f, content)
	if obj.AdvertOutpoint != "" || obj.PendingAdvertOutpoint != "" {
		t.Fatalf("unlisted upload has an advert: %+v", obj)
	}
	cdn := storageRequest(t, f.srv, http.MethodGet, "/cdn/"+obj.ID, "", nil)
	if cdn.Code != http.StatusOK || !bytes.Equal(cdn.Body.Bytes(), content) {
		t.Fatalf("CDN = %d %q", cdn.Code, cdn.Body.String())
	}

	pulled := []byte("pulled, never listed")
	hash := sha256.Sum256(pulled)
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		return pullResponse(http.StatusOK, pulled, int64(len(pulled))), nil
	}))
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
		"sourceURL": "https://public.example/content", "sha256": hex.EncodeToString(hash[:]), "retentionPeriod": 60,
	})
	if status != http.StatusOK || answer["status"] != "success" {
		t.Fatalf("pull = %d %#v", status, answer)
	}
	pulledID, _ := answer["objectID"].(string)
	if got, ok, _ := f.store.Get(pulledID); !ok || got.AdvertOutpoint != "" || got.PendingAdvertOutpoint != "" {
		t.Fatalf("unlisted pull = %+v ok=%v", got, ok)
	}
	if cdn := storageRequest(t, f.srv, http.MethodGet, "/cdn/"+pulledID, "", nil); cdn.Code != http.StatusOK || !bytes.Equal(cdn.Body.Bytes(), pulled) {
		t.Fatalf("pulled CDN = %d %q", cdn.Code, cdn.Body.String())
	}

	// The retry pass mints nothing and, once each file's recovery has come
	// back empty, does not ask the wallet again.
	advertiser := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", fixtureSubmit(f))
	if _, err := f.store.RetryAdvertisements(context.Background(), advertiser); err != nil {
		t.Fatal(err)
	}
	lists := f.wallet.listCalls.Load()
	if _, err := f.store.RetryAdvertisements(context.Background(), advertiser); err != nil {
		t.Fatal(err)
	}
	if got := f.wallet.listCalls.Load(); got != lists {
		t.Fatalf("retry passes listed the wallet %d more times, want 0", got-lists)
	}
	f.mu.Lock()
	steaks := len(f.steaks)
	f.mu.Unlock()
	if f.wallet.createCalls.Load() != 0 || f.wallet.signCalls.Load() != 0 || steaks != 0 {
		t.Fatalf("unlisted node acted: creates=%d signs=%d steaks=%d", f.wallet.createCalls.Load(), f.wallet.signCalls.Load(), steaks)
	}
	if uhrpLookupCount(t, f, uhrpURL) != 0 || f.store.Status().PendingAdverts != 0 {
		t.Fatalf("unlisted file is listed or pending: %+v", f.store.Status())
	}
}

// A mint that reached the wallet before a crash is still recovered (submitted
// and recorded) by the retry pass of a node that restarts unlisted, with no
// new wallet action.
func TestStorageUnlistedRetryRecoversCrashedMint(t *testing.T) {
	f := newStorageUploadFixture(t)
	obj := putStorageFile(t, f.store, "", "text/plain", []byte("minted before the crash"), 60)
	advertiser := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", fixtureSubmit(f))
	if _, _, err := advertiser.Mint(context.Background(), obj); err != nil {
		t.Fatal(err)
	}
	restartStorageServer(t, f, true)
	waitStorage(t, func() bool { got, _, _ := f.store.Get(obj.ID); return got.AdvertOutpoint != "" })
	if f.wallet.createCalls.Load() != 1 {
		t.Fatalf("recovery made a wallet action: creates=%d", f.wallet.createCalls.Load())
	}
}

// waitStorage waits for the background retry pass to make done true.
func waitStorage(t *testing.T, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatal("the retry pass did not finish")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStorageUnlistedPaidRenewExtendsWithNoAdvert(t *testing.T) {
	f := newPaidStorageFixtureWithConfig(t, paidStorageRate, func(cfg *ServerConfig) { cfg.StorageUnlisted = true })
	client := payingClient(t, brc105BuiltValid)
	up, before, uhrpURL := paidUpload(t, f, client, randomBytes(t, 4096))
	price := quotedPrice(t, f, before.Size, 43200)
	renewed, err := up.RenewFile(context.Background(), uhrpURL, 43200)
	if err != nil || renewed.Amount != price || renewed.PrevExpiryTime != before.Expiry || renewed.NewExpiryTime != before.Expiry+43200*60 {
		t.Fatalf("RenewFile = %+v, %v; want %d -> %d for %d", renewed, err, before.Expiry, before.Expiry+43200*60, price)
	}
	after, _, _ := f.store.Get(before.ID)
	if after.Expiry != before.Expiry+43200*60 || after.AdvertOutpoint != "" || after.PendingAdvertOutpoint != "" {
		t.Fatalf("renewed object = %+v", after)
	}
	if paid := f.wallet.internalized(); len(paid) != 2 || paid[1] != uint64(price) {
		t.Fatalf("node wallet internalized %v, want the upload and one %d", paid, price)
	}
	if f.wallet.createCalls.Load() != 0 || f.wallet.signCalls.Load() != 0 {
		t.Fatalf("unlisted renewal made a wallet action: creates=%d signs=%d", f.wallet.createCalls.Load(), f.wallet.signCalls.Load())
	}
}

// A file advertised while the node listed keeps that advert and its term,
// unchanged, when the node stops listing: its renewal is refused
// (ERR_RENEWAL_NEEDS_LISTING) and the advert lapses at the expiry it carries.
func TestStorageRenewAfterListingStopsKeepsOldAdvert(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("advertised, then unlisted"))
	if before.AdvertOutpoint == "" {
		t.Fatalf("listed upload has no advert: %+v", before)
	}
	restartStorageServer(t, f, true)
	creates := f.wallet.createCalls.Load()
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/renew", map[string]any{"uhrpUrl": uhrpURL, "additionalMinutes": 30})
	if status != http.StatusConflict || answer["code"] != "ERR_RENEWAL_NEEDS_LISTING" {
		t.Fatalf("renew = %d %#v", status, answer)
	}
	after, _, _ := f.store.Get(before.ID)
	if after.Expiry != before.Expiry || after.AdvertOutpoint != before.AdvertOutpoint || f.wallet.createCalls.Load() != creates {
		t.Fatalf("refused object = %+v, creates %d -> %d", after, creates, f.wallet.createCalls.Load())
	}
	if uhrpLookupCount(t, f, uhrpURL) != 1 {
		t.Fatal("the old advert left the overlay")
	}
}

func TestStorageTakedownAfterListingStopsRevokesOldAdvert(t *testing.T) {
	f := newStorageUploadFixture(t)
	obj, uhrpURL := uploadStorageObject(t, f, []byte("advertised, then taken down unlisted"))
	if obj.AdvertOutpoint == "" || uhrpLookupCount(t, f, uhrpURL) != 1 {
		t.Fatalf("listed upload has no advert: %+v", obj)
	}
	restartStorageServer(t, f, true)
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/delete", map[string]any{"target": obj.ID})
	if status != http.StatusOK {
		t.Fatalf("delete = %d %#v", status, answer)
	}
	waitStorage(t, func() bool { st := f.store.Status(); return st.FileCount == 0 && st.Used == 0 })
	if f.wallet.sendWithCalls.Load() != 1 || uhrpLookupCount(t, f, uhrpURL) != 0 {
		t.Fatalf("advert not revoked: sendWith=%d", f.wallet.sendWithCalls.Load())
	}
}

// Turning listing on (a restart that lists) lets the existing retry pass
// advertise every unexpired file the node stored unlisted: one mint each.
func TestStorageListingTurnedOnAdvertisesStoredFiles(t *testing.T) {
	f := newUnlistedStorageFixture(t)
	first, firstURL := uploadStorageObject(t, f, []byte("stored unlisted, first"))
	second := putStorageFile(t, f.store, "", "text/plain", []byte("stored unlisted, second"), 60)
	if f.wallet.createCalls.Load() != 0 {
		t.Fatalf("unlisted uploads minted %d adverts", f.wallet.createCalls.Load())
	}
	restartStorageServer(t, f, false)
	waitStorage(t, func() bool {
		a, _, _ := f.store.Get(first.ID)
		b, _, _ := f.store.Get(second.ID)
		return a.AdvertOutpoint != "" && b.AdvertOutpoint != ""
	})
	if got := f.wallet.createCalls.Load(); got != 2 {
		t.Fatalf("mints = %d, want one per file", got)
	}
	if uhrpLookupCount(t, f, firstURL) != 1 {
		t.Fatal("advertised file is not on the overlay")
	}
}

func TestAdminStorageReportsListing(t *testing.T) {
	for _, unlisted := range []bool{false, true} {
		f := newStorageUploadFixtureWithServer(t, nil, nil, func(cfg *ServerConfig) { cfg.StorageUnlisted = unlisted })
		status, answer := storageAuthFetch(t, f, f.operator, http.MethodGet, "/admin/storage", nil)
		if status != http.StatusOK || answer["listing"] != !unlisted {
			t.Fatalf("unlisted=%v: /admin/storage = %d %#v", unlisted, status, answer)
		}
	}
}
