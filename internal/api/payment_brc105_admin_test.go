package api

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func brc105AdminFixture(t *testing.T) (*Server, *brc105RecoveryStore, string) {
	t.Helper()
	store, err := openBRC105RecoveryStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	srv := testServer(t)
	srv.paymentGate = &PaymentGate{brc105: &brc105Gate{recovery: store}}
	return srv, store, store.dir
}

func brc105AdminSave(t *testing.T, store *brc105RecoveryStore, txid string) string {
	t.Helper()
	if err := store.reserve(); err != nil {
		t.Fatal(err)
	}
	name, err := store.save(brc105RecoveryRecord{TxID: txid, BEEF: []byte("beef-secret-bytes"), OutputIndex: 2, Derivation: "sealed-secret-tuple"})
	if err != nil {
		t.Fatal(err)
	}
	return name
}

// The operator lists the records left behind and deletes one that will never
// be inserted. The listing names no BEEF, no sealed tuple and no payer.
func TestAdminBRC105RecoveryListsAndDeletesRecords(t *testing.T) {
	srv, store, dir := brc105AdminFixture(t)
	txid := strings.Repeat("ab", 32)
	name := brc105AdminSave(t, store, txid)
	store.release(name) // no request owns it now
	id := strings.TrimSuffix(name, ".json")
	corrupt := strings.Repeat("cd", 32) + "-0000000000000000"
	if err := os.WriteFile(filepath.Join(dir, corrupt+".json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	live := brc105AdminSave(t, store, strings.Repeat("ef", 32)) // still owned by its request

	list := tokenAdminRequest(srv, http.MethodGet, "/admin/brc105/recovery", "test-token", "")
	if list.Code != http.StatusOK {
		t.Fatalf("list status = %d: %s", list.Code, list.Body.String())
	}
	body := list.Body.String()
	for _, secret := range []string{"sealed-secret-tuple", base64.StdEncoding.EncodeToString([]byte("beef-secret-bytes")), "derivation", "beef"} {
		if strings.Contains(body, secret) {
			t.Fatalf("the listing carries %q: %s", secret, body)
		}
	}
	var got brc105RecoveryList
	if err := json.Unmarshal(list.Body.Bytes(), &got); err != nil || got.Total != 3 {
		t.Fatalf("list = %s (%v), want 3 records", body, err)
	}
	byID := map[string]brc105RecoveryEntry{}
	for _, entry := range got.Records {
		byID[entry.ID] = entry
	}
	if e := byID[id]; e.TxID != txid || e.OutputIndex != 2 || e.Live || !e.Readable {
		t.Fatalf("sound record = %+v", e)
	}
	if e := byID[corrupt]; e.Readable || e.TxID != strings.Repeat("cd", 32) {
		t.Fatalf("corrupt record = %+v, want unreadable with its txid", e)
	}
	if e := byID[strings.TrimSuffix(live, ".json")]; !e.Live {
		t.Fatalf("a record a request owns is not marked live: %+v", e)
	}

	if rec := tokenAdminRequest(srv, http.MethodDelete, "/admin/brc105/recovery/"+strings.TrimSuffix(live, ".json"), "test-token", ""); rec.Code != http.StatusConflict {
		t.Fatalf("delete of a live record = %d, want 409", rec.Code)
	}
	if rec := tokenAdminRequest(srv, http.MethodDelete, "/admin/brc105/recovery/not-an-id", "test-token", ""); rec.Code != http.StatusBadRequest {
		t.Fatalf("delete of a malformed id = %d, want 400", rec.Code)
	}
	if rec := tokenAdminRequest(srv, http.MethodDelete, "/admin/brc105/recovery/"+strings.Repeat("00", 32)+"-0000000000000000", "test-token", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("delete of an unknown id = %d, want 404", rec.Code)
	}
	if rec := tokenAdminRequest(srv, http.MethodDelete, "/admin/brc105/recovery/"+id, "wrong-token", ""); rec.Code == http.StatusOK {
		t.Fatalf("delete with a wrong token = %d, want a refusal", rec.Code)
	}
	if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
		t.Fatalf("a refused delete removed the record: %v", err)
	}
	for _, target := range []string{id, corrupt} {
		if rec := tokenAdminRequest(srv, http.MethodDelete, "/admin/brc105/recovery/"+target, "test-token", ""); rec.Code != http.StatusOK {
			t.Fatalf("delete %s = %d: %s", target, rec.Code, rec.Body.String())
		}
		if _, err := os.Stat(filepath.Join(dir, target+".json")); !os.IsNotExist(err) {
			t.Fatalf("record %s still on disk after delete: %v", target, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, live)); err != nil {
		t.Fatalf("the live record is gone after the other deletes: %v", err)
	}
}

// A node that takes no BRC-105 payment has no records to list.
func TestAdminBRC105RecoveryAbsentWithoutBRC105(t *testing.T) {
	srv := testServer(t)
	if rec := tokenAdminRequest(srv, http.MethodGet, "/admin/brc105/recovery", "test-token", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("list without BRC-105 = %d, want 404", rec.Code)
	}
}

// Both methods pass a browser preflight, like every admin route.
func TestAdminBRC105RecoveryPreflight(t *testing.T) {
	srv := testServer(t)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/admin/brc105/recovery"},
		{http.MethodDelete, "/admin/brc105/recovery/" + strings.Repeat("0", 64) + "-" + strings.Repeat("0", 16)},
	} {
		request := httptest.NewRequest(http.MethodOptions, tc.path, nil)
		request.Header.Set("Origin", "https://client.invalid")
		request.Header.Set("Access-Control-Request-Method", tc.method)
		recorder := httptest.NewRecorder()
		srv.Handler().ServeHTTP(recorder, request)
		if recorder.Code != http.StatusNoContent || !headerHasToken(recorder.Header().Get("Access-Control-Allow-Methods"), tc.method) {
			t.Fatalf("%s preflight = %d, allow-methods %q", tc.method, recorder.Code, recorder.Header().Get("Access-Control-Allow-Methods"))
		}
	}
}
