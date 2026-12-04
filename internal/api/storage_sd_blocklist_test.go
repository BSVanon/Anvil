package api

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/netguard"
	filestorage "github.com/BSVanon/Anvil/internal/storage"
)

func TestStorageBlocklistRefusesCustomerPutAndOperatorUpload(t *testing.T) {
	f := newStorageUploadFixture(t)
	data := []byte("blocked after streaming")
	hash := sha256.Sum256(data)
	hashHex := hex.EncodeToString(hash[:])
	status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": len(data), "retentionPeriod": 60,
	})
	if status != http.StatusOK {
		t.Fatalf("issue customer-style upload = %d %#v", status, issued)
	}
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/blocklist", map[string]any{"sha256": hashHex})
	if status != http.StatusOK {
		t.Fatalf("block = %d %#v", status, answer)
	}
	put := storageDirectPut(t, f, issued["uploadURL"].(string), data)
	if _, code, _ := storageCodedError(t, put); put.Code != http.StatusForbidden || code != "ERR_HASH_BLOCKED" {
		t.Fatalf("blocked PUT = %d %s", put.Code, put.Body.String())
	}
	if st := f.store.Status(); st.Used != 0 || st.Reserved != 0 || st.FileCount != 0 {
		t.Fatalf("blocked PUT left storage: %+v", st)
	}
	entries, err := filepath.Glob(filepath.Join(f.store.Options().Dir, "objects", "*"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("blocked PUT left files: %v, %v", entries, err)
	}
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/upload", map[string]any{
		"fileSize": len(data), "retentionPeriod": 60, "sha256": hashHex,
	})
	if status != http.StatusForbidden || answer["code"] != "ERR_HASH_BLOCKED" {
		t.Fatalf("blocked operator upload = %d %#v", status, answer)
	}
	if got := f.wallet.createCalls.Load(); got != 0 {
		t.Fatalf("blocked uploads made %d wallet actions", got)
	}
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodGet, "/admin/storage/blocklist", nil)
	hashes, _ := answer["hashes"].([]any)
	if status != http.StatusOK || len(hashes) != 1 || hashes[0] != hashHex {
		t.Fatalf("blocklist = %d %#v", status, answer)
	}
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodDelete, "/admin/storage/blocklist/"+hashHex, nil)
	if status != http.StatusOK || answer["status"] != "success" || f.store.IsHashBlocked(hashHex) {
		t.Fatalf("unblock = %d %#v blocked=%v", status, answer, f.store.IsHashBlocked(hashHex))
	}
}

func TestStorageCorruptBlocklistBootFailsClosedButReadsAndTakedownsWork(t *testing.T) {
	f := newStorageUploadFixture(t)
	obj, _ := uploadStorageObject(t, f, []byte("survives corrupt blocklist"))
	f.store.SetAdvertiser(nil)
	opts := f.store.Options()
	if err := f.store.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(opts.Dir, "hash-blocklist"), []byte("corrupt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := filestorage.Open(opts)
	if err != nil {
		t.Fatalf("corrupt blocklist stopped boot: %v", err)
	}
	t.Cleanup(func() { _ = reopened.Close() })
	f.store = reopened
	f.srv.SetStorage(reopened, opts)

	if cdn := storageRequest(t, f.srv, http.MethodGet, "/cdn/"+obj.ID, "", nil); cdn.Code != http.StatusOK {
		t.Fatalf("CDN with corrupt blocklist = %d %s", cdn.Code, cdn.Body.String())
	}
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
		"fileSize": 1, "retentionPeriod": 60,
	})
	if status != http.StatusServiceUnavailable || answer["code"] != "ERR_INTERNAL_UPLOAD" {
		t.Fatalf("upload with corrupt blocklist = %d %#v", status, answer)
	}
	var hits atomic.Int32
	netguard.SetRoundTripperForTest(t, paymentRoundTripFunc(func(*http.Request) (*http.Response, error) {
		hits.Add(1)
		return pullResponse(http.StatusOK, []byte("x"), 1), nil
	}))
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/pull", map[string]any{
		"sourceURL": "https://public.example/x", "sha256": strings.Repeat("0", 64), "retentionPeriod": 60,
	})
	if status != http.StatusServiceUnavailable || hits.Load() != 0 {
		t.Fatalf("pull with corrupt blocklist = %d %#v hits=%d", status, answer, hits.Load())
	}
	if result := doctorResultByID(t, f.srv.adminDoctorStorageResults(), "storage.blocklist"); result.Status != doctor.StatusFail {
		t.Fatalf("corrupt blocklist doctor = %+v", result)
	}
	status, answer = storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/delete", map[string]any{"target": obj.ID})
	if status != http.StatusOK {
		t.Fatalf("takedown with corrupt blocklist = %d %#v", status, answer)
	}
}

func TestStorageBlockDeleteTakesDownEveryMatchingObject(t *testing.T) {
	f := newStorageUploadFixture(t)
	data := []byte("same blocked content")
	for i := 0; i < 2; i++ {
		status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
			"fileSize": len(data), "retentionPeriod": 60,
		})
		if status != http.StatusOK {
			t.Fatalf("issue upload %d = %d %#v", i, status, issued)
		}
		if put := storageDirectPut(t, f, issued["uploadURL"].(string), data); put.Code != http.StatusOK {
			t.Fatalf("put %d = %d %s", i, put.Code, put.Body.String())
		}
	}
	hash := sha256.Sum256(data)
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/blocklist", map[string]any{
		"sha256": hex.EncodeToString(hash[:]), "delete": true,
	})
	if status != http.StatusOK || answer["deleted"] != float64(2) {
		t.Fatalf("block --delete = %d %#v", status, answer)
	}
	if st := f.store.Status(); st.FileCount != 0 || st.Used != 0 {
		t.Fatalf("block --delete left storage: %+v", st)
	}
}

func TestStorageBlockDeleteMarksEveryMatchBeforeFirstFailure(t *testing.T) {
	f := newStorageUploadFixture(t)
	data := []byte("block delete failure content")
	objects := make([]filestorage.Object, 0, 2)
	for range 2 {
		status, issued := storageAuthFetch(t, f, f.operator, http.MethodPost, "/upload", map[string]any{
			"fileSize": len(data), "retentionPeriod": 60,
		})
		if status != http.StatusOK {
			t.Fatalf("issue upload = %d %#v", status, issued)
		}
		if put := storageDirectPut(t, f, issued["uploadURL"].(string), data); put.Code != http.StatusOK {
			t.Fatalf("put = %d %s", put.Code, put.Body.String())
		}
		listed, _, err := f.store.List("", false, 10)
		if err != nil {
			t.Fatal(err)
		}
		objects = listed
	}
	f.store.SetAdvertiser(nil)
	f.wallet.failCreateOnce.Store(true)
	hash := sha256.Sum256(data)
	status, answer := storageAuthFetch(t, f, f.operator, http.MethodPost, "/admin/storage/blocklist", map[string]any{
		"sha256": hex.EncodeToString(hash[:]), "delete": true,
	})
	if status != http.StatusInternalServerError || answer["code"] != "ERR_INTERNAL" {
		t.Fatalf("failing block --delete = %d %#v", status, answer)
	}
	if listed, _, err := f.store.List("", true, 10); err != nil || len(listed) != 0 {
		t.Fatalf("block --delete failure exposed marked objects: %+v err=%v", listed, err)
	}
	for _, obj := range objects {
		if _, ok, err := f.store.Get(obj.ID); err != nil || ok {
			t.Fatalf("marked object %s visible after failure: ok=%v err=%v", obj.ID, ok, err)
		}
	}
}

func TestStorageSDActionsRequireOperator(t *testing.T) {
	f := newStorageUploadFixture(t)
	hash := hex.EncodeToString(make([]byte, 32))
	requests := []struct {
		method, path, body string
	}{
		{http.MethodPost, "/admin/storage/delete", `{"target":"x"}`},
		{http.MethodGet, "/admin/storage/blocklist", ""},
		{http.MethodPost, "/admin/storage/blocklist", `{"sha256":"` + hash + `"}`},
		{http.MethodDelete, "/admin/storage/blocklist/" + hash, ""},
		{http.MethodPost, "/admin/storage/pull", `{"sourceURL":"https://public.example/x"}`},
	}
	for _, tc := range requests {
		request, err := http.NewRequest(tc.method, "https://storage.invalid"+tc.path, io.NopCloser(strings.NewReader(tc.body)))
		if err != nil {
			t.Fatal(err)
		}
		response, err := f.client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusUnauthorized && response.StatusCode != http.StatusForbidden {
			t.Errorf("non-operator %s %s = %d", tc.method, tc.path, response.StatusCode)
		}
	}
}
