package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	authhttp "github.com/bsv-blockchain/go-sdk/auth/clients/authhttp"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

func storageAuthFetch(t *testing.T, f *storageUploadFixture, caller sdkwallet.Interface, method, path string, payload any) (int, map[string]any) {
	t.Helper()
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
	}
	response, err := authhttp.New(caller, authhttp.WithHttpClient(f.client)).Fetch(
		context.Background(), "https://storage.invalid"+path,
		&authhttp.SimplifiedFetchRequestOptions{
			Method: method, Headers: map[string]string{"Content-Type": "application/json"}, Body: body,
		})
	if err != nil {
		t.Fatalf("AuthFetch %s %s: %v", method, path, err)
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(response.Body)
	var answer map[string]any
	if err := json.Unmarshal(raw, &answer); err != nil {
		t.Fatalf("decode %d %q: %v", response.StatusCode, raw, err)
	}
	return response.StatusCode, answer
}

func storageDirectPut(t *testing.T, f *storageUploadFixture, uploadURL string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPut, uploadURL, bytes.NewReader(data))
	request.Header.Set("Content-Type", "application/octet-stream")
	recorder := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(recorder, request)
	return recorder
}

func uploadStorageObject(t *testing.T, f *storageUploadFixture, data []byte) (filestorage.Object, string) {
	t.Helper()
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": len(data), "retentionPeriod": 60,
	})
	uploadURL, _ := issued["uploadURL"].(string)
	if status != http.StatusOK || issued["status"] != "success" || issued["amount"] != float64(0) || uploadURL == "" {
		t.Fatalf("upload issue = %d %#v", status, issued)
	}
	put := storageDirectPut(t, f, uploadURL, data)
	if put.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s", put.Code, put.Body.String())
	}
	objects, _, err := f.store.List("", false, 10)
	if err != nil || len(objects) != 1 {
		t.Fatalf("stored objects = %+v, %v", objects, err)
	}
	hash := sha256.Sum256(data)
	uhrpURL, err := sdkstorage.GetURLForHash(hash[:])
	if err != nil {
		t.Fatal(err)
	}
	return objects[0], uhrpURL
}

func TestStorageHashMismatchRefusedAndDeleted(t *testing.T) {
	f := newStorageUploadFixture(t)
	wanted, actual := []byte("expected bytes"), []byte("different data")
	if len(wanted) != len(actual) {
		t.Fatal("test inputs must have equal length")
	}
	hash := sha256.Sum256(wanted)
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/upload", map[string]any{
		"fileSize": len(actual), "retentionPeriod": 60, "sha256": hex.EncodeToString(hash[:]),
	})
	if status != http.StatusOK {
		t.Fatalf("admin upload issue = %d %#v", status, issued)
	}
	put := storageDirectPut(t, f, issued["uploadURL"].(string), actual)
	if _, code, _ := storageCodedError(t, put); put.Code != http.StatusBadRequest || code != "ERR_HASH_MISMATCH" {
		t.Fatalf("mismatch = %d %s", put.Code, put.Body.String())
	}
	if status := f.store.Status(); status.Used != 0 || status.Reserved != 0 || status.FileCount != 0 {
		t.Fatalf("mismatch left storage behind: %+v", status)
	}
	entries, err := os.ReadDir(filepath.Join(f.store.Options().Dir, "objects"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("mismatch left object files: %v, %v", entries, err)
	}
	preflight := storageRequest(t, f.srv, http.MethodOptions, "/put", "", map[string]string{
		"Origin": "https://client.invalid", "Access-Control-Request-Method": http.MethodPut,
	})
	if preflight.Code != http.StatusNoContent || preflight.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("PUT preflight = %d %v", preflight.Code, preflight.Header())
	}
	// This fixture prices storage at 0 (the operator's subsidy): a customer
	// authenticated by BRC-31 is issued an upload free, with no 402, while a
	// request without BRC-31 authentication is refused before anything else.
	_, _, outsider := newKeyWallet(t)
	status, answer := storageAuthFetch(t, f, outsider, http.MethodPost, "/upload", map[string]any{
		"fileSize": 4, "retentionPeriod": 60,
	})
	if status != http.StatusOK || answer["amount"] != float64(0) || answer["uploadURL"] == "" {
		t.Fatalf("subsidized customer upload = %d %#v", status, answer)
	}
	unauthenticated := storageRequest(t, f.srv, http.MethodPost, "/upload", `{"fileSize":4,"retentionPeriod":60}`,
		map[string]string{"Content-Type": "application/json"})
	if unauthenticated.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated upload = %d %s", unauthenticated.Code, unauthenticated.Body.String())
	}
}

type storageUnreadBody struct{ responded *atomic.Bool }

func (b storageUnreadBody) Read([]byte) (int, error) {
	if !b.responded.Load() {
		panic("unauthorized upload body was read before the response")
	}
	return 0, io.EOF
}

type storageResponseTracker struct {
	http.ResponseWriter
	responded *atomic.Bool
}

func (w storageResponseTracker) WriteHeader(status int) {
	w.responded.Store(true)
	w.ResponseWriter.WriteHeader(status)
}

func (w storageResponseTracker) Write(body []byte) (int, error) {
	w.responded.Store(true)
	return w.ResponseWriter.Write(body)
}

func TestStoragePutVerifiesHMACBeforeBodyRead(t *testing.T) {
	f := newStorageUploadFixture(t)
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
	query := uploadURL.Query()
	query.Set("hmac", strings.Repeat("00", 32))
	uploadURL.RawQuery = query.Encode()
	var responded atomic.Bool
	request := httptest.NewRequest(http.MethodPut, uploadURL.String(), storageUnreadBody{responded: &responded})
	request.ContentLength = 4
	recorder := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(storageResponseTracker{ResponseWriter: recorder, responded: &responded}, request)
	if _, code, _ := storageCodedError(t, recorder); recorder.Code != http.StatusUnauthorized || code != "ERR_INVALID_HMAC" {
		t.Fatalf("invalid HMAC = %d %s", recorder.Code, recorder.Body.String())
	}
}

type storageEngineFacilitator struct{ eng *engine.Engine }

func (f storageEngineFacilitator) Lookup(ctx context.Context, _ string, question *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return f.eng.Lookup(ctx, question)
}

func TestStorageAdvertFoundAndStockDownloaderFetchesHash(t *testing.T) {
	f := newStorageUploadFixture(t)
	content := []byte("stock downloader verifies these bytes")
	obj, uhrpURL := uploadStorageObject(t, f, content)
	if obj.AdvertOutpoint == "" || len(obj.AdvertBEEF) == 0 {
		t.Fatalf("stored object has no advert: %+v", obj)
	}
	query, _ := json.Marshal(topics.UHRPLookupQuery{UhrpUrl: uhrpURL})
	answer, err := f.eng.Lookup(context.Background(), &lookup.LookupQuestion{Service: topics.UHRPLookupServiceName, Query: query})
	if err != nil || answer.Type != lookup.AnswerTypeOutputList || len(answer.Outputs) != 1 {
		t.Fatalf("ls_uhrp lookup = %+v, %v", answer, err)
	}
	resolver := lookup.NewLookupResolver(&lookup.LookupResolver{
		Facilitator: storageEngineFacilitator{eng: f.eng}, NetworkPreset: overlay.NetworkMainnet,
		HostOverrides: map[string][]string{topics.UHRPLookupServiceName: {"https://storage.invalid"}},
	})
	downloader := sdkstorage.NewStorageDownloader(
		sdkstorage.DownloaderConfig{Network: overlay.NetworkMainnet},
		sdkstorage.WithLookupResolver(resolver), sdkstorage.WithDownloaderClient(f.client),
	)
	download, err := downloader.Download(context.Background(), uhrpURL)
	if err != nil || !bytes.Equal(download.Data, content) || download.MimeType != "application/octet-stream" {
		t.Fatalf("stock download = %q type %q, %v", download.Data, download.MimeType, err)
	}
}

func TestStorageRenewRemovesOldOutpoint(t *testing.T) {
	f := newStorageUploadFixture(t)
	before, uhrpURL := uploadStorageObject(t, f, []byte("renew this object"))
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/renew", map[string]any{
		"uhrpUrl": uhrpURL, "additionalMinutes": 30,
	})
	if status != http.StatusOK || answer["newExpiryTime"] != float64(before.Expiry+30*60) {
		t.Fatalf("renew = %d %#v", status, answer)
	}
	after, ok, err := f.store.Get(before.ID)
	if err != nil || !ok || after.AdvertOutpoint == before.AdvertOutpoint {
		t.Fatalf("renewed object = %+v, %v, old %s", after, err, before.AdvertOutpoint)
	}
	f.mu.Lock()
	steak := f.steaks[len(f.steaks)-1][topics.UHRPTopicName]
	f.mu.Unlock()
	if steak == nil || len(steak.OutputsToAdmit) != 1 || len(steak.CoinsRemoved) != 1 || steak.CoinsRemoved[0] != 0 {
		t.Fatalf("renew STEAK = %+v", steak)
	}
	query, _ := json.Marshal(topics.UHRPLookupQuery{UhrpUrl: uhrpURL})
	lookupAnswer, err := f.eng.Lookup(context.Background(), &lookup.LookupQuestion{Service: topics.UHRPLookupServiceName, Query: query})
	if err != nil || len(lookupAnswer.Outputs) != 1 {
		t.Fatalf("lookup after renew = %+v, %v", lookupAnswer, err)
	}
	_, _, txid, err := transaction.ParseBeef(lookupAnswer.Outputs[0].Beef)
	if err != nil || txid == nil || txid.String() == before.AdvertOutpoint[:64] {
		t.Fatalf("lookup retained old outpoint %s: txid %v err %v", before.AdvertOutpoint, txid, err)
	}
	// A customer renews only their own uploads: another identity does not
	// see the operator's file, and nothing about it is extended.
	_, _, outsider := newKeyWallet(t)
	status, answer = storageAuthFetch(t, f, outsider, http.MethodPost, "/renew", map[string]any{
		"uhrpUrl": uhrpURL, "additionalMinutes": 30,
	})
	if status != http.StatusNotFound || answer["code"] != "ERR_OLD_ADVERTISEMENT_NOT_FOUND" {
		t.Fatalf("outsider renew = %d %#v", status, answer)
	}
	if unchanged, _, _ := f.store.Get(before.ID); unchanged.Expiry != after.Expiry || unchanged.AdvertOutpoint != after.AdvertOutpoint {
		t.Fatalf("outsider renew changed the object: %+v vs %+v", unchanged, after)
	}
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodPost, "/renew", map[string]any{
		"uhrpUrl": uhrpURL, "additionalMinutes": 1.5,
	})
	if status != http.StatusBadRequest || answer["code"] != "ERR_INVALID_TIME" {
		t.Fatalf("fractional renew = %d %#v", status, answer)
	}
}

func TestExpiredStorageObjectReturns404AndDeletesBytes(t *testing.T) {
	f := newStorageUploadFixture(t)
	obj, _ := uploadStorageObject(t, f, []byte("short lived"))
	f.clock.Advance(61 * time.Minute)
	request := httptest.NewRequest(http.MethodGet, "https://storage.invalid/cdn/"+url.PathEscape(obj.ID), nil)
	recorder := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(recorder, request)
	if _, code, _ := storageCodedError(t, recorder); recorder.Code != http.StatusNotFound || code != "ERR_NOT_FOUND" {
		t.Fatalf("expired GET = %d %s", recorder.Code, recorder.Body.String())
	}
	if status := f.store.Status(); status.Used != 0 || status.FileCount != 0 {
		t.Fatalf("expired object bytes remain: %+v", status)
	}
}
