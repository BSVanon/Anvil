package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodeaction"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func TestStorageTakedownDroppedWalletResultResumesOnceAfterRestart(t *testing.T) {
	f := newStorageUploadFixture(t)
	obj, _ := uploadStorageObject(t, f, []byte("restart-safe takedown"))
	f.store.SetAdvertiser(nil)
	f.wallet.dropSignResult.Store(true)

	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/delete", map[string]any{"target": obj.ID})
	if status != http.StatusInternalServerError || answer["code"] != "ERR_INTERNAL" {
		t.Fatalf("delete with dropped wallet result = %d %#v", status, answer)
	}
	if _, ok, err := f.store.Get(obj.ID); err != nil || ok {
		t.Fatalf("marked object remained publicly gettable: ok=%v err=%v", ok, err)
	}
	if objects, _, err := f.store.List("", true, 10); err != nil || len(objects) != 0 {
		t.Fatalf("marked object remained listed: %+v, %v", objects, err)
	}
	if _, ok, err := f.store.FindByHash(obj.Hash, ""); err != nil || ok {
		t.Fatalf("marked object remained findable: ok=%v err=%v", ok, err)
	}
	cdn := storageRequest(t, f.srv, http.MethodGet, "/cdn/"+obj.ID, "", nil)
	if cdn.Code != http.StatusNotFound {
		t.Fatalf("marked object CDN = %d, want 404", cdn.Code)
	}
	if got := f.wallet.createCalls.Load(); got != 2 {
		t.Fatalf("wallet CreateAction calls before restart = %d, want mint + one revoke", got)
	}
	if got := f.wallet.signCalls.Load(); got != 1 {
		t.Fatalf("wallet SignAction calls before restart = %d, want one revoke", got)
	}

	opts := f.store.Options()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := filestorage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	submit := filestorage.SubmitAdvert(func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		_, err := f.eng.Submit(ctx, tagged, engine.SubmitModeHistorical, nil)
		return err
	})
	advertiser := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", submit)
	if _, err := restarted.RetryAdvertisements(context.Background(), advertiser); err != nil {
		t.Fatalf("restart takedown retry: %v", err)
	}
	if st := restarted.Status(); st.FileCount != 0 || st.Used != 0 {
		t.Fatalf("restart takedown left storage: %+v", st)
	}
	createCalls, signCalls := f.wallet.createCalls.Load(), f.wallet.signCalls.Load()
	if _, err := restarted.RetryAdvertisements(context.Background(), advertiser); err != nil {
		t.Fatal(err)
	}
	if f.wallet.createCalls.Load() != createCalls || f.wallet.signCalls.Load() != signCalls {
		t.Fatalf("retry after takedown made wallet action: create %d->%d sign %d->%d",
			createCalls, f.wallet.createCalls.Load(), signCalls, f.wallet.signCalls.Load())
	}
	if got := f.wallet.abortCalls.Load(); got != 1 {
		t.Fatalf("dropped SignAction aborts = %d, want 1", got)
	}
	if got := f.wallet.networkCalls.Load(); got != 2 {
		t.Fatalf("wallet network actions = %d, want mint + one revocation", got)
	}
	f.wallet.mu.Lock()
	labels := append([]string(nil), f.wallet.lastRevocationLabels...)
	f.wallet.mu.Unlock()
	expectedTag := "object_identifier_" + hex.EncodeToString([]byte(obj.ID))
	if !f.wallet.revocationCreateNoSend.Load() || !f.wallet.revocationSignNoSend.Load() || f.wallet.sendWithCalls.Load() != 1 {
		t.Fatalf("revocation ordering options: createNoSend=%v signNoSend=%v sendWith=%d",
			f.wallet.revocationCreateNoSend.Load(), f.wallet.revocationSignNoSend.Load(), f.wallet.sendWithCalls.Load())
	}
	if len(labels) != 3 || !storageTagsMatch(labels, []string{"uhrp revocation", expectedTag, nodeaction.Label}, sdkwallet.QueryModeAll) {
		t.Fatalf("revocation labels = %v", labels)
	}
}

func TestStorageTakedownDroppedCreateResultAbortsThenRevokesOnce(t *testing.T) {
	f := newStorageUploadFixture(t)
	obj, _ := uploadStorageObject(t, f, []byte("dropped create takedown"))
	f.store.SetAdvertiser(nil)
	f.wallet.dropCreateResult.Store(true)

	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/delete", map[string]any{"target": obj.ID})
	if status != http.StatusInternalServerError || answer["code"] != "ERR_INTERNAL" {
		t.Fatalf("delete with dropped CreateAction = %d %#v", status, answer)
	}
	if got := f.wallet.signCalls.Load(); got != 0 {
		t.Fatalf("SignAction calls before restart = %d, want 0", got)
	}

	opts := f.store.Options()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	restarted, err := filestorage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	advertiser := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		_, err := f.eng.Submit(ctx, tagged, engine.SubmitModeHistorical, nil)
		return err
	})
	if _, err := restarted.RetryAdvertisements(context.Background(), advertiser); err != nil {
		t.Fatalf("restart dropped CreateAction: %v", err)
	}
	if st := restarted.Status(); st.FileCount != 0 || st.Used != 0 {
		t.Fatalf("dropped CreateAction left storage: %+v", st)
	}
	if got := f.wallet.abortCalls.Load(); got != 1 {
		t.Fatalf("dropped CreateAction aborts = %d, want 1", got)
	}
	// The reference never reached the node, so the node's label-and-age abort failed the action.
	if got := f.wallet.abortNodeCalls.Load(); got != 1 {
		t.Fatalf("node-action aborts = %d, want 1", got)
	}
	if got := f.wallet.networkCalls.Load(); got != 2 {
		t.Fatalf("wallet network actions = %d, want mint + one revocation", got)
	}
}

func TestStorageTakedownDurableTransitionsResumeAfterRestart(t *testing.T) {
	points := []string{
		filestorage.TakedownAfterMarker,
		filestorage.TakedownBeforeReferenceKept,
		filestorage.TakedownAfterCreateAction,
		filestorage.TakedownAfterSignAction,
		filestorage.TakedownAfterBEEFWrite,
		filestorage.TakedownAfterSubmit,
		filestorage.TakedownAfterUnlink,
	}
	for _, point := range points {
		t.Run(point, func(t *testing.T) {
			var fired atomic.Bool
			f := newStorageUploadFixtureConfigured(t, nil, func(opts *filestorage.Options) {
				opts.TakedownFailpoint = func(got string) error {
					if got == point && !fired.Swap(true) {
						return errors.New("takedown crash point")
					}
					return nil
				}
			})
			obj, _ := uploadStorageObject(t, f, []byte("transition "+point))
			f.store.SetAdvertiser(nil)
			if err := f.store.TakedownObject(context.Background(), f.srv.storageInstalled().advertiser, obj.ID); err == nil || !fired.Load() {
				t.Fatalf("takedown at %q = %v, fired=%v", point, err, fired.Load())
			}
			if _, ok, err := f.store.Get(obj.ID); err != nil || ok {
				t.Fatalf("marked object at %q remained visible: ok=%v err=%v", point, ok, err)
			}

			opts := f.store.Options()
			if err := f.store.Close(); err != nil {
				t.Fatal(err)
			}
			restarted, err := filestorage.Open(opts)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = restarted.Close() })
			advertiser := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", func(ctx context.Context, tagged overlay.TaggedBEEF) error {
				_, err := f.eng.Submit(ctx, tagged, engine.SubmitModeHistorical, nil)
				return err
			})
			if _, err := restarted.RetryAdvertisements(context.Background(), advertiser); err != nil {
				t.Fatalf("resume after %q: %v", point, err)
			}
			if st := restarted.Status(); st.FileCount != 0 || st.Used != 0 {
				t.Fatalf("resume after %q left storage: %+v", point, st)
			}
			if got := f.wallet.networkCalls.Load(); got != 2 {
				t.Fatalf("network actions after %q = %d, want mint + one revocation", point, got)
			}
		})
	}
}

func TestStorageTakedownRacingRenewalRevokesSingleSuccessor(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var block atomic.Bool
	var once sync.Once
	var baseSubmit, wrappedSubmit filestorage.SubmitAdvert
	f := newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		baseSubmit = next
		wrappedSubmit = func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if block.Load() {
				once.Do(func() { close(entered) })
				<-release
			}
			return next(ctx, tagged)
		}
		return wrappedSubmit
	})
	obj, uhrpURL := uploadStorageObject(t, f, []byte("renewal takedown race"))
	f.store.SetAdvertiser(nil)
	advertiser := filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", wrappedSubmit)
	block.Store(true)
	renewed := make(chan error, 1)
	go func() {
		_, _, err := f.store.RenewObject(context.Background(), advertiser, obj.ID, "", obj.Expiry+3600)
		renewed <- err
	}()
	<-entered
	if err := f.store.TakedownObject(context.Background(), advertiser, obj.ID); err != nil {
		t.Fatalf("mark racing takedown: %v", err)
	}
	if _, ok, err := f.store.Get(obj.ID); err != nil || ok {
		t.Fatalf("racing takedown did not hide object: ok=%v err=%v", ok, err)
	}
	block.Store(false)
	close(release)
	if err := <-renewed; !errors.Is(err, filestorage.ErrTakedown) {
		t.Fatalf("racing renewal error = %v, want takedown", err)
	}
	if _, err := f.store.RetryAdvertisements(context.Background(), filestorage.NewAdvertiser(f.wallet, "https://storage.invalid", baseSubmit)); err != nil {
		t.Fatalf("finish racing takedown: %v", err)
	}
	if st := f.store.Status(); st.FileCount != 0 || st.Used != 0 {
		t.Fatalf("racing takedown left storage: %+v", st)
	}
	if got := f.wallet.createCalls.Load(); got != 4 {
		t.Fatalf("racing takedown CreateAction calls = %d, want mint + renewal + revoke + sendWith", got)
	}
	if got := f.wallet.signCalls.Load(); got != 2 {
		t.Fatalf("racing takedown SignAction calls = %d, want renewal + revoke", got)
	}
	query, _ := json.Marshal(topics.UHRPLookupQuery{UhrpUrl: uhrpURL})
	answer, err := f.eng.Lookup(context.Background(), &lookup.LookupQuestion{Service: topics.UHRPLookupServiceName, Query: query})
	if err != nil || len(answer.Outputs) != 0 {
		t.Fatalf("lookup retained racing advert: %+v, %v", answer, err)
	}
}

func TestStorageTakedownRacingInitialAdvertLeavesNoAdvert(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var block atomic.Bool
	var once sync.Once
	f := newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if block.Load() {
				once.Do(func() { close(entered) })
				<-release
			}
			return next(ctx, tagged)
		}
	})
	f.store.SetAdvertiser(nil)
	data := []byte("initial advert takedown race")
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": len(data), "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatalf("issue upload = %d %#v", status, issued)
	}
	uploadURL := issued["uploadURL"].(string)
	parsed, err := url.Parse(uploadURL)
	if err != nil {
		t.Fatal(err)
	}
	objectID := parsed.Query().Get("objectID")
	block.Store(true)
	putDone := make(chan int, 1)
	go func() { putDone <- storageDirectPut(t, f, uploadURL, data).Code }()
	<-entered
	if err := f.store.TakedownObject(context.Background(), f.srv.storageInstalled().advertiser, objectID); err != nil {
		t.Fatalf("mark initial advert race: %v", err)
	}
	block.Store(false)
	close(release)
	if code := <-putDone; code != http.StatusInternalServerError {
		t.Fatalf("racing PUT = %d, want advertisement/takedown conflict", code)
	}
	if _, err := f.store.RetryAdvertisements(context.Background(), f.srv.storageInstalled().advertiser); err != nil {
		t.Fatalf("finish initial advert race: %v", err)
	}
	if status := f.store.Status(); status.FileCount != 0 || status.Used != 0 {
		t.Fatalf("initial advert race left storage: %+v", status)
	}
	hash := sha256.Sum256(data)
	query, _ := json.Marshal(topics.UHRPLookupQuery{ContentHash: hex.EncodeToString(hash[:])})
	answer, err := f.eng.Lookup(context.Background(), &lookup.LookupQuestion{Service: topics.UHRPLookupServiceName, Query: query})
	if err != nil || len(answer.Outputs) != 0 {
		t.Fatalf("initial advert race retained lookup: %+v, %v", answer, err)
	}
}

func TestStorageTakedownRacingUploadCommitHasOneConsistentWinner(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	f := newStorageUploadFixtureConfigured(t, nil, func(opts *filestorage.Options) {
		opts.BeforeCommit = func() {
			once.Do(func() { close(entered) })
			<-release
		}
	})
	data := []byte("upload commit race")
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": len(data), "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatalf("issue upload = %d %#v", status, issued)
	}
	uploadURL := issued["uploadURL"].(string)
	parsed, err := url.Parse(uploadURL)
	if err != nil {
		t.Fatal(err)
	}
	objectID := parsed.Query().Get("objectID")
	putDone := make(chan int, 1)
	go func() { putDone <- storageDirectPut(t, f, uploadURL, data).Code }()
	<-entered
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/delete", map[string]any{"target": objectID})
	if status != http.StatusNotFound || answer["code"] != "ERR_NOT_FOUND" {
		t.Fatalf("pre-commit takedown = %d %#v", status, answer)
	}
	close(release)
	if code := <-putDone; code != http.StatusOK {
		t.Fatalf("winning upload commit = %d", code)
	}
	if objects, _, err := f.store.List("", false, 10); err != nil || len(objects) != 1 || objects[0].ID != objectID {
		t.Fatalf("upload winner is inconsistent: %+v err=%v", objects, err)
	}
}

func TestStorageTakedownMarkerWinsExpiryCleanupRace(t *testing.T) {
	var failed atomic.Bool
	f := newStorageUploadFixtureConfigured(t, nil, func(opts *filestorage.Options) {
		opts.TakedownFailpoint = func(point string) error {
			if point == filestorage.TakedownAfterMarker && !failed.Swap(true) {
				return errors.New("pause after takedown marker")
			}
			return nil
		}
	})
	obj, _ := uploadStorageObject(t, f, []byte("expiry cleanup race"))
	f.store.SetAdvertiser(nil)
	f.clock.Advance(61 * time.Minute)
	if err := f.store.TakedownObject(context.Background(), f.srv.storageInstalled().advertiser, obj.ID); err == nil {
		t.Fatal("marker failpoint did not stop takedown")
	}
	if deleted, err := f.store.ExpireObjects(); err != nil || deleted != 0 {
		t.Fatalf("expiry cleanup crossed takedown marker: deleted=%d err=%v", deleted, err)
	}
	if _, err := f.store.RetryAdvertisements(context.Background(), f.srv.storageInstalled().advertiser); err != nil {
		t.Fatalf("finish expiry race: %v", err)
	}
	if status := f.store.Status(); status.FileCount != 0 || status.Used != 0 {
		t.Fatalf("expiry race left storage: %+v", status)
	}
}

func TestStorageTakedownFindsAndRevokesLostRenewalTip(t *testing.T) {
	f := newStorageUploadFixture(t)
	obj, uhrpURL := uploadStorageObject(t, f, []byte("lost renewal successor"))
	f.store.SetAdvertiser(nil)
	advertiser := f.srv.storageInstalled().advertiser
	f.wallet.dropSignResult.Store(true)
	if _, _, err := f.store.RenewObject(context.Background(), advertiser, obj.ID, "", obj.Expiry+3600); err == nil {
		t.Fatal("renewal with dropped SignAction result unexpectedly succeeded")
	}
	if err := f.store.TakedownObject(context.Background(), advertiser, obj.ID); err != nil {
		t.Fatalf("takedown lost renewal: %v", err)
	}
	if got := f.wallet.networkCalls.Load(); got != 3 {
		t.Fatalf("network actions = %d, want mint + renewal + one revocation", got)
	}
	query, _ := json.Marshal(topics.UHRPLookupQuery{UhrpUrl: uhrpURL})
	answer, err := f.eng.Lookup(context.Background(), &lookup.LookupQuestion{Service: topics.UHRPLookupServiceName, Query: query})
	if err != nil || len(answer.Outputs) != 0 {
		t.Fatalf("lookup retained lost renewal successor: %+v, %v", answer, err)
	}
}
