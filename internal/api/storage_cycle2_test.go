package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

type storageDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadline time.Time
}

func (w *storageDeadlineRecorder) SetReadDeadline(deadline time.Time) error {
	if deadline.After(w.deadline) {
		w.deadline = deadline
	}
	return nil
}

func TestIssuedUploadUsesWirePrecisionAndReadDeadline(t *testing.T) {
	f := newStorageUploadFixture(t)
	f.clock.Advance(123456789 * time.Nanosecond)
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 4, "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatalf("upload issue = %d %#v", status, issued)
	}
	uploadURL, err := url.Parse(issued["uploadURL"].(string))
	if err != nil {
		t.Fatal(err)
	}
	reservation, ok := f.store.Reservation(uploadURL.Query().Get("objectID"))
	if !ok {
		t.Fatal("issued upload has no reservation")
	}
	wireExpiry, err := time.Parse(time.RFC3339, uploadURL.Query().Get("expiry"))
	if err != nil || !reservation.UploadExpiry.Equal(wireExpiry) {
		t.Fatalf("reserved expiry %s != wire expiry %s: %v", reservation.UploadExpiry, wireExpiry, err)
	}
	request := httptest.NewRequest(http.MethodPut, uploadURL.String(), bytes.NewReader([]byte("data")))
	request.Header.Set("Content-Type", "application/octet-stream")
	recorder := &storageDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	f.srv.Handler().ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", recorder.Code, recorder.Body.String())
	}
	wantDeadline := reservation.Expires.Add(time.Duration(f.store.Options().UploadWindowMinutes) * time.Minute)
	if !recorder.deadline.Equal(wantDeadline) {
		t.Fatalf("read deadline = %s, want %s", recorder.deadline, wantDeadline)
	}
}

func TestStorageUploadReferenceErrorParity(t *testing.T) {
	f := newStorageUploadFixture(t)
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 1, "retentionPeriod": 1.5,
	})
	if status != http.StatusBadRequest || answer["code"] != "ERR_NO_RETENTION_PERIOD" {
		t.Fatalf("fractional retention = %d %#v", status, answer)
	}
	query := url.Values{
		"fileSize": {"1"}, "objectID": {"../bad"}, "expiry": {f.clock.Now().Add(time.Hour).Format(time.RFC3339)},
		"uploader": {"02aa"}, "hmac": {"invalid"},
	}
	put := storageRequest(t, f.srv, http.MethodPut, "/put?"+query.Encode(), "x", nil)
	if _, code, _ := storageCodedError(t, put); put.Code != http.StatusBadRequest || code != "ERR_INVALID_OBJECT_ID" {
		t.Fatalf("invalid object ID = %d %s", put.Code, put.Body.String())
	}
}

func TestLegacyStorageWithoutPublicURLKeepsServingButUploadIsUnavailable(t *testing.T) {
	_, nodeHex, baseWallet := newKeyWallet(t)
	_, operatorHex, operatorWallet := newKeyWallet(t)
	wallet := &storageActionWallet{Interface: baseWallet, t: t}
	srv := NewServer(ServerConfig{
		Wallet: wallet, IdentityPub: nodeHex,
		Admin:         AdminConfig{OperatorKeys: []string{operatorHex}, Mode: "standard"},
		StorageSubmit: func(context.Context, overlay.TaggedBEEF) error { return nil },
	})
	t.Cleanup(srv.Close)
	store, _ := newStorageTestStore(t, nil)
	srv.SetStorage(store, store.Options())
	f := &storageUploadFixture{
		srv: srv, store: store, operator: operatorWallet,
		client: &http.Client{Transport: adminHandlerTransport{handler: srv.Handler()}},
	}
	status, answer := storageAuthFetch(t, f, operatorWallet, http.MethodPost, "/upload", map[string]any{
		"fileSize": 4, "retentionPeriod": 60,
	})
	if status != http.StatusServiceUnavailable || answer["code"] != "ERR_INTERNAL_UPLOAD" {
		t.Fatalf("upload without public URL = %d %#v", status, answer)
	}
}

func TestFinalizedAdvertSubmitFailureStaysPendingAndRetries(t *testing.T) {
	var fail atomic.Bool
	fail.Store(true)
	f := newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if fail.Load() {
				return errors.New("submit unavailable")
			}
			return next(ctx, tagged)
		}
	})
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 7, "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatalf("upload issue = %d %#v", status, issued)
	}
	put := storageDirectPut(t, f, issued["uploadURL"].(string), []byte("pending"))
	if put.Code != http.StatusInternalServerError {
		t.Fatalf("failed submit PUT = %d %s", put.Code, put.Body.String())
	}
	objects, _, err := f.store.List("", false, 10)
	if err != nil || len(objects) != 1 || objects[0].PendingAdvertOutpoint == "" || objects[0].AdvertOutpoint != "" {
		t.Fatalf("pending object = %+v, %v", objects, err)
	}
	if got := f.store.Status().PendingAdverts; got != 1 {
		t.Fatalf("pending advert status = %d, want 1", got)
	}
	fail.Store(false)
	if _, err := f.store.RetryAdvertisements(context.Background(), f.srv.storageInstalled().advertiser); err != nil {
		t.Fatal(err)
	}
	// The background pass woken by the failed PUT may hold the advert lock
	// while the explicit pass runs (which then skips the object), and may be
	// in its backoff afterwards: poll the stored object, running the pass
	// again until the admitted advert is current, with a deadline.
	deadline := time.Now().Add(10 * time.Second)
	after, ok, err := f.store.Get(objects[0].ID)
	for (err == nil && ok && (after.AdvertOutpoint == "" || after.PendingAdvertOutpoint != "")) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		if _, err := f.store.RetryAdvertisements(context.Background(), f.srv.storageInstalled().advertiser); err != nil {
			t.Fatal(err)
		}
		after, ok, err = f.store.Get(objects[0].ID)
	}
	if err != nil || !ok || after.AdvertOutpoint == "" || after.PendingAdvertOutpoint != "" {
		t.Fatalf("retried object = %+v, ok=%v err=%v", after, ok, err)
	}
}

func TestPendingAdvertResubmitsAfterRestart(t *testing.T) {
	f := newStorageUploadFixtureWithSubmit(t, func(filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(context.Context, overlay.TaggedBEEF) error { return errors.New("submit unavailable") }
	})
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 7, "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatal(issued)
	}
	if put := storageDirectPut(t, f, issued["uploadURL"].(string), []byte("restart")); put.Code != http.StatusInternalServerError {
		t.Fatalf("PUT = %d %s", put.Code, put.Body.String())
	}
	objects, _, _ := f.store.List("", false, 10)
	opts := f.store.Options()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := filestorage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	submitted := make(chan struct{}, 1)
	srv := NewServer(ServerConfig{
		Wallet: f.wallet, IdentityPub: f.nodeHex, PublicURL: "https://storage.invalid",
		Admin: AdminConfig{OperatorKeys: []string{f.opHex}, Mode: "standard"},
		StorageSubmit: func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			_, submitErr := f.eng.Submit(ctx, tagged, engine.SubmitModeHistorical, nil)
			if submitErr == nil {
				submitted <- struct{}{}
			}
			return submitErr
		},
	})
	srv.SetStorage(reopened, reopened.Options())
	select {
	case <-submitted:
	case <-time.After(2 * time.Second):
		t.Fatal("startup did not resubmit the pending advert")
	}
	if err := reopened.Close(); err != nil {
		t.Fatal(err)
	}
	srv.Close()
	verified, err := filestorage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer verified.Close()
	after, ok, err := verified.Get(objects[0].ID)
	if err != nil || !ok || after.AdvertOutpoint == "" || after.PendingAdvertOutpoint != "" {
		t.Fatalf("restarted object = %+v, ok=%v err=%v", after, ok, err)
	}
}

func TestCommittedObjectWithoutAdvertIsReconciled(t *testing.T) {
	f := newStorageUploadFixture(t)
	obj := putStorageFile(t, f.store, "02aa", "text/plain", []byte("missed mint"), 60)
	if _, err := f.store.RetryAdvertisements(context.Background(), f.srv.storageInstalled().advertiser); err != nil {
		t.Fatal(err)
	}
	after, ok, err := f.store.Get(obj.ID)
	if err != nil || !ok || after.AdvertOutpoint == "" {
		t.Fatalf("reconciled object = %+v, ok=%v err=%v", after, ok, err)
	}
}

func TestExpiryWaitsForAdvertSubmissionToFinish(t *testing.T) {
	entered, release := make(chan struct{}, 1), make(chan struct{})
	f := newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			entered <- struct{}{}
			<-release
			return next(ctx, tagged)
		}
	})
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 6, "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatal(issued)
	}
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- storageDirectPut(t, f, issued["uploadURL"].(string), []byte("flight")) }()
	<-entered
	f.clock.Advance(61 * time.Minute)
	if count, err := f.store.ExpireObjects(); err != nil || count != 0 {
		t.Fatalf("expiry during submit = %d, %v", count, err)
	}
	objects, _, _ := f.store.List("", true, 10)
	if len(objects) != 1 {
		t.Fatalf("expiry deleted in-flight object: %+v", objects)
	}
	close(release)
	if put := <-result; put.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", put.Code, put.Body.String())
	}
	recorded, ok, _ := f.store.Get(objects[0].ID)
	if !ok || recorded.AdvertOutpoint == "" {
		t.Fatalf("admitted advert was not recorded: %+v", recorded)
	}
	if count, err := f.store.ExpireObjects(); err != nil || count != 1 {
		t.Fatalf("expiry after record = %d, %v", count, err)
	}
}

func TestRenewalFinalizationReplacesSpentAdvertAsPending(t *testing.T) {
	var fail atomic.Bool
	admitted := make(chan struct{}, 1)
	f := newStorageUploadFixtureWithSubmit(t, func(next filestorage.SubmitAdvert) filestorage.SubmitAdvert {
		return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
			if fail.Load() {
				return errors.New("submit unavailable")
			}
			err := next(ctx, tagged)
			if err == nil {
				admitted <- struct{}{}
			}
			return err
		}
	})
	before, uhrpURL := uploadStorageObject(t, f, []byte("renew pending"))
	<-admitted
	fail.Store(true)
	status, _ := storageAuthFetch(t, f, f.operator, http.MethodPost, "/renew", map[string]any{
		"uhrpUrl": uhrpURL, "additionalMinutes": 30,
	})
	if status != http.StatusInternalServerError {
		t.Fatalf("renew submit failure = %d", status)
	}
	pending, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || pending.AdvertOutpoint != "" || pending.PendingAdvertOutpoint == "" || pending.Expiry != before.Expiry+1800 {
		t.Fatalf("pending renewal = %+v, ok=%v err=%v", pending, ok, err)
	}
	fail.Store(false)
	if _, err := f.store.RetryAdvertisements(context.Background(), f.srv.storageInstalled().advertiser); err != nil {
		t.Fatal(err)
	}
	select {
	case <-admitted:
	case <-time.After(2 * time.Second):
		t.Fatal("pending renewal was not resubmitted")
	}
	opts := f.store.Options()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	verified, err := filestorage.Open(opts)
	if err != nil {
		t.Fatal(err)
	}
	defer verified.Close()
	after, _, _ := verified.Get(before.ID)
	if after.AdvertOutpoint == "" || after.PendingAdvertOutpoint != "" || after.AdvertOutpoint == before.AdvertOutpoint {
		t.Fatalf("retried renewal = %+v", after)
	}
}

func TestWalletMintFailureDeletesCommittedUpload(t *testing.T) {
	f := newStorageUploadFixture(t)
	f.wallet.failCreate.Store(true)
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 4, "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatal(issued)
	}
	if put := storageDirectPut(t, f, issued["uploadURL"].(string), []byte("fail")); put.Code != http.StatusInternalServerError {
		t.Fatalf("PUT = %d %s", put.Code, put.Body.String())
	}
	if state := f.store.Status(); state.FileCount != 0 || state.Used != 0 || state.PendingAdverts != 0 {
		t.Fatalf("wallet refusal kept upload: %+v", state)
	}
}

func TestStorageAdvertResubmitAlreadyAdmittedSucceeds(t *testing.T) {
	f := newStorageUploadFixture(t)
	obj, _ := uploadStorageObject(t, f, []byte("submit twice"))
	currentSubmitter := filestorage.NewAdvertiser(nil, "https://storage.invalid", func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		_, err := f.eng.Submit(ctx, tagged, engine.SubmitModeCurrent, nil)
		return err
	})
	err := currentSubmitter.Submit(context.Background(), filestorage.Advertisement{
		Outpoint: obj.AdvertOutpoint, BEEF: obj.AdvertBEEF,
	})
	if err != nil {
		t.Fatalf("resubmit admitted advert: %v", err)
	}
}
