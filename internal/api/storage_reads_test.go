package api

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/storage"
	sdkstorage "github.com/bsv-blockchain/go-sdk/storage"
	sdkwallet "github.com/bsv-blockchain/go-sdk/wallet"
)

// storageTestURL is the UHRP URL of data, computed here with the go-sdk
// helper and SHA-256, independently of the store.
func storageTestURL(t *testing.T, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	u, err := sdkstorage.GetURLForHash(sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func stockUploader(t *testing.T, base string, w sdkwallet.Interface) *sdkstorage.Uploader {
	t.Helper()
	up, err := sdkstorage.NewUploader(sdkstorage.UploaderConfig{StorageURL: base, Wallet: w})
	if err != nil {
		t.Fatal(err)
	}
	return up
}

// stockList calls the stock client's ListUploads and decodes its answer into
// the client's UploadMetadata and into the reference server's JSON shape.
func stockList(t *testing.T, up *sdkstorage.Uploader) map[string]int64 {
	t.Helper()
	raw, err := up.ListUploads(context.Background())
	if err != nil {
		t.Fatalf("ListUploads: %v", err)
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var meta []sdkstorage.UploadMetadata
	if err := json.Unmarshal(encoded, &meta); err != nil {
		t.Fatalf("decode as []UploadMetadata: %v", err)
	}
	var reference []struct {
		UhrpURL    string `json:"uhrpUrl"`
		ExpiryTime int64  `json:"expiryTime"`
	}
	if err := json.Unmarshal(encoded, &reference); err != nil || len(reference) != len(meta) {
		t.Fatalf("decode as the reference shape: %v (%d vs %d)", err, len(reference), len(meta))
	}
	got := make(map[string]int64, len(meta))
	for i, m := range meta {
		if m.UhrpURL == "" || m.UhrpURL != reference[i].UhrpURL || m.ExpiryTime != reference[i].ExpiryTime {
			t.Fatalf("entry %d decodes differently: %+v vs %+v", i, m, reference[i])
		}
		got[m.UhrpURL] = m.ExpiryTime
	}
	return got
}

// GET /find and GET /list answer exactly what the stock go-sdk storage client
// reads, over BRC-31: find gives name, size (a string), type and expiry for
// the caller's own file; list gives only the caller's live uploads, including
// for the operator identity; expired files are left out.
func TestFindAndListDecodeWithStockClient(t *testing.T) {
	srv, _ := buildTestServerBRC31(t, nil)
	store, clock := newStorageTestStore(t, nil)
	srv.SetStorage(store, store.Options())
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	_, aliceHex, alice := newKeyWallet(t)
	_, bobHex, bob := newKeyWallet(t)
	_, opHex, op := newKeyWallet(t)
	srv.admin.replaceOperatorKeys([]string{opHex})

	hello, picture, other := []byte("hello"), []byte("\x89PNG picture bytes"), []byte("bob's file")
	a1 := putStorageFile(t, store, aliceHex, "text/plain", hello, 60)
	a2 := putStorageFile(t, store, aliceHex, "image/png", picture, 120)
	b1 := putStorageFile(t, store, bobHex, "", other, 60)
	b2 := putStorageFile(t, store, bobHex, "text/plain", hello, 60) // same content, Bob's own copy
	op1 := putStorageFile(t, store, opHex, "text/plain", []byte("operator file"), 120)

	ctx := context.Background()
	aliceUp, bobUp, opUp := stockUploader(t, ts.URL, alice), stockUploader(t, ts.URL, bob), stockUploader(t, ts.URL, op)
	found, err := aliceUp.FindFile(ctx, storageTestURL(t, hello))
	if err != nil {
		t.Fatalf("FindFile: %v", err)
	}
	if want := (sdkstorage.FindFileData{Name: a1.ID, Size: "5", MimeType: "text/plain", ExpiryTime: a1.Expiry}); found != want {
		t.Fatalf("FindFile = %+v, want %+v", found, want)
	}
	if found.ExpiryTime != clock.Now().Add(60*time.Minute).Unix() {
		t.Fatalf("expiryTime %d is not unix seconds of the retention end", found.ExpiryTime)
	}
	if found, err := bobUp.FindFile(ctx, storageTestURL(t, hello)); err != nil || found.Name != b2.ID {
		t.Fatalf("Bob's find = %+v %v, want his own copy %s", found, err, b2.ID)
	}
	if _, err := bobUp.FindFile(ctx, storageTestURL(t, picture)); err == nil {
		t.Fatal("Bob found Alice's file")
	}

	wantAlice := map[string]int64{storageTestURL(t, hello): a1.Expiry, storageTestURL(t, picture): a2.Expiry}
	if got := stockList(t, aliceUp); !sameExpiries(got, wantAlice) {
		t.Fatalf("Alice's list = %v, want %v", got, wantAlice)
	}
	if got := stockList(t, bobUp); len(got) != 2 || got[storageTestURL(t, other)] != b1.Expiry {
		t.Fatalf("Bob's list = %v", got)
	}
	if got := stockList(t, opUp); len(got) != 1 || got[storageTestURL(t, []byte("operator file"))] != op1.Expiry {
		t.Fatalf("operator list = %v, want only its own file", got)
	}

	clock.Advance(61 * time.Minute)
	if got := stockList(t, aliceUp); len(got) != 1 || got[storageTestURL(t, picture)] != a2.Expiry {
		t.Fatalf("Alice's list after expiry = %v, want only the 120-minute file", got)
	}
	if got := stockList(t, opUp); len(got) != 1 {
		t.Fatalf("operator list after expiry = %v", got)
	}
	if _, err := aliceUp.FindFile(ctx, storageTestURL(t, hello)); err == nil {
		t.Fatal("an expired file was found")
	}

	for _, tc := range []struct {
		target, code string
		status       int
	}{
		{"/find", "ERR_NO_UHRP_URL", http.StatusBadRequest},
		{"/find?uhrpUrl=" + url.QueryEscape("uhrp://not-a-url"), "ERR_NOT_FOUND", http.StatusNotFound},
		{"/find?uhrpUrl=" + url.QueryEscape(storageTestURL(t, []byte("never stored"))), "ERR_NOT_FOUND", http.StatusNotFound},
	} {
		body, status, _ := authGet(t, alice, ts.URL+tc.target)
		if status != tc.status || body["status"] != "error" || body["code"] != tc.code || body["description"] == "" {
			t.Errorf("%s = %d %v, want %d %s", tc.target, status, body, tc.status, tc.code)
		}
	}

	for _, path := range []string{"/find", "/list"} {
		plain := storageRequest(t, srv, http.MethodGet, path, "", nil)
		if plain.Code != http.StatusUnauthorized {
			t.Errorf("unauthenticated %s = %d, want 401", path, plain.Code)
		}
		preflight := storageRequest(t, srv, http.MethodOptions, path, "", map[string]string{
			"Origin": "https://app.example", "Access-Control-Request-Method": "GET",
		})
		if preflight.Code != http.StatusNoContent {
			t.Errorf("preflight %s = %d", path, preflight.Code)
		}
		requireCORS(t, preflight, "preflight "+path)
	}

	srv.SetStorage(nil, storage.Options{})
	for _, path := range []string{"/find?uhrpUrl=" + url.QueryEscape(storageTestURL(t, hello)), "/list"} {
		body, status, _ := authGet(t, alice, ts.URL+path)
		if status != http.StatusNotFound || body["status"] != "error" || body["code"] != "ERR_STORAGE_DISABLED" {
			t.Errorf("storage off %s = %d %v", path, status, body)
		}
	}
}

func sameExpiries(got, want map[string]int64) bool {
	if len(got) != len(want) {
		return false
	}
	for k, v := range want {
		if got[k] != v {
			return false
		}
	}
	return true
}

// GET /admin/storage is the capacity read: every field, with storage on and
// off. GET /admin/storage/files lists every file with expired ones flagged.
// Both refuse non-operators.
func TestAdminStorageCapacityAndFiles(t *testing.T) {
	srv := testServer(t)
	operator := map[string]string{"Authorization": "Bearer test-token"}
	for _, path := range []string{"/admin/storage", "/admin/storage/files"} {
		if w := storageRequest(t, srv, http.MethodGet, path, "", nil); w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
			t.Fatalf("non-operator %s = %d, want refused", path, w.Code)
		}
	}

	offDir := t.TempDir()
	srv.SetStorage(nil, storage.Options{
		Dir: offDir, MaxBytes: 7 << 20, MinFreeBytes: 3 << 30, MaxObjectBytes: 1 << 20,
		MinRetentionMinutes: 60, MaxRetentionMinutes: 600,
		FreeBytes: func(string) (int64, error) { return 9 << 30, nil },
	})
	off := storageRequest(t, srv, http.MethodGet, "/admin/storage", "", operator)
	var offStatus storage.Status
	if err := json.Unmarshal(off.Body.Bytes(), &offStatus); off.Code != http.StatusOK || err != nil {
		t.Fatalf("storage off = %d %s", off.Code, off.Body.String())
	}
	if offStatus.Enabled || offStatus.MaxBytes != 7<<20 || offStatus.FreeDisk == nil || *offStatus.FreeDisk != 9<<30 || offStatus.FileCount != 0 {
		t.Fatalf("storage off status = %+v", offStatus)
	}
	if w := storageRequest(t, srv, http.MethodGet, "/admin/storage/files", "", operator); w.Code != http.StatusNotFound {
		t.Fatalf("files with storage off = %d %s", w.Code, w.Body.String())
	} else if _, code, _ := storageCodedError(t, w); code != "ERR_STORAGE_DISABLED" {
		t.Fatalf("files with storage off code = %s", code)
	}

	store, clock := newStorageTestStore(t, nil)
	srv.SetStorage(store, store.Options())
	first := putStorageFile(t, store, "02aa", "text/plain", []byte("first file"), 60)
	second := putStorageFile(t, store, "02bb", "", []byte("second, longer file"), 120)
	if _, err := store.Reserve(100, 60, time.Hour); err != nil {
		t.Fatal(err)
	}
	on := storageRequest(t, srv, http.MethodGet, "/admin/storage", "", operator)
	var keys map[string]any
	if err := json.Unmarshal(on.Body.Bytes(), &keys); on.Code != http.StatusOK || err != nil {
		t.Fatalf("storage on = %d %s", on.Code, on.Body.String())
	}
	wantKeys := []string{"enabled", "max_bytes", "used", "reserved", "free_disk", "floor", "max_object",
		"min_retention_minutes", "max_retention_minutes", "price_per_gb_month_sats", "file_count", "pending_adverts", "draining", "draining_reason", "last_expiry", "listing"}
	if len(keys) != len(wantKeys) {
		t.Fatalf("capacity keys = %v, want %v", keys, wantKeys)
	}
	for _, key := range wantKeys {
		if _, ok := keys[key]; !ok {
			t.Fatalf("capacity read lacks %q: %v", key, keys)
		}
	}
	var st storage.Status
	if err := json.Unmarshal(on.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	want := storage.Status{
		Enabled: true, MaxBytes: 10 << 20, Used: first.Size + second.Size, Reserved: 100,
		Floor: 5 * storageTestGiB, MaxObject: 1 << 20, MinRetentionMinutes: 60, MaxRetentionMinutes: 525600, FileCount: 2,
		LastExpiry: second.Expiry,
	}
	if st.FreeDisk == nil || *st.FreeDisk != 100*storageTestGiB {
		t.Fatalf("free_disk = %v", st.FreeDisk)
	}
	st.FreeDisk = nil
	if st != want {
		t.Fatalf("capacity = %+v, want %+v", st, want)
	}

	clock.Advance(61 * time.Minute)
	w := storageRequest(t, srv, http.MethodGet, "/admin/storage/files", "", operator)
	var files struct {
		Status    string             `json:"status"`
		Files     []storageAdminFile `json:"files"`
		Truncated bool               `json:"truncated"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &files); w.Code != http.StatusOK || err != nil || files.Status != "success" || files.Truncated {
		t.Fatalf("files = %d %s", w.Code, w.Body.String())
	}
	if len(files.Files) != 2 {
		t.Fatalf("files = %+v, want both, the expired one flagged", files.Files)
	}
	byID := map[string]storageAdminFile{}
	for _, f := range files.Files {
		byID[f.ObjectID] = f
	}
	if f := byID[first.ID]; !f.Expired || f.Uploader != "02aa" || f.UhrpURL != storageTestURL(t, []byte("first file")) || f.MimeType != "text/plain" {
		t.Fatalf("first file entry = %+v", f)
	}
	if f := byID[second.ID]; f.Expired || f.Uploader != "02bb" || f.Size != second.Size || f.ExpiryTime != second.Expiry {
		t.Fatalf("second file entry = %+v", f)
	}
}
