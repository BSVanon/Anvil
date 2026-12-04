package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/counters"
	"github.com/BSVanon/Anvil/internal/storage"
)

// POST /quote answers the reference storage server's shape: 200 {quote} for a
// file that fits, and {status:"error", code, description} with the reference
// codes and HTTP 400 otherwise. A file that would not fit now (cap or floor)
// is ERR_STORAGE_FULL; nothing is reserved either way.
func TestStorageQuoteAnswersReferenceShapeAndCodes(t *testing.T) {
	store, _ := newStorageTestStore(t, nil)
	srv := testServer(t)
	srv.SetStorage(store, store.Options())
	jsonHeader := map[string]string{"Content-Type": "application/json"}

	ok := storageRequest(t, srv, http.MethodPost, "/quote", `{"fileSize":1024,"retentionPeriod":60}`, jsonHeader)
	var quote struct {
		Quote *int64 `json:"quote"`
	}
	if err := decodeStrict(ok.Body.Bytes(), &quote); ok.Code != http.StatusOK || err != nil || quote.Quote == nil || *quote.Quote != 0 {
		t.Fatalf("quote = %d %s (%v), want 200 {quote:0}", ok.Code, ok.Body.String(), err)
	}
	requireCORS(t, ok, "POST /quote")
	numericStrings := storageRequest(t, srv, http.MethodPost, "/quote", `{"fileSize":"2048","retentionPeriod":"120"}`, jsonHeader)
	if numericStrings.Code != http.StatusOK {
		t.Fatalf("numeric strings = %d %s, want 200 as the reference server accepts them", numericStrings.Code, numericStrings.Body.String())
	}

	cases := []struct {
		name, body, code string
		status           int
	}{
		{"no body", ``, "ERR_NO_SIZE", 400},
		{"not JSON", `fileSize=1`, "ERR_NO_SIZE", 400},
		{"missing size", `{"retentionPeriod":60}`, "ERR_NO_SIZE", 400},
		{"zero size", `{"fileSize":0,"retentionPeriod":60}`, "ERR_NO_SIZE", 400},
		{"null size", `{"fileSize":null,"retentionPeriod":60}`, "ERR_NO_SIZE", 400},
		{"missing retention", `{"fileSize":10}`, "ERR_NO_RETENTION_PERIOD", 400},
		{"zero retention", `{"fileSize":10,"retentionPeriod":0}`, "ERR_NO_RETENTION_PERIOD", 400},
		{"negative size", `{"fileSize":-5,"retentionPeriod":60}`, "ERR_INVALID_SIZE", 400},
		{"fractional size", `{"fileSize":1.5,"retentionPeriod":60}`, "ERR_INVALID_SIZE", 400},
		{"text size", `{"fileSize":"big","retentionPeriod":60}`, "ERR_INVALID_SIZE", 400},
		{"string zero size", `{"fileSize":"0","retentionPeriod":60}`, "ERR_INVALID_SIZE", 400},
		{"size over the object limit", `{"fileSize":1048577,"retentionPeriod":60}`, "ERR_INVALID_SIZE", 400},
		{"retention under the minimum", `{"fileSize":10,"retentionPeriod":59}`, "ERR_INVALID_RETENTION_PERIOD", 400},
		{"fractional retention", `{"fileSize":10,"retentionPeriod":60.5}`, "ERR_INVALID_RETENTION_PERIOD", 400},
		{"retention over the maximum", `{"fileSize":10,"retentionPeriod":525601}`, "ERR_INVALID_RETENTION_PERIOD", 400},
	}
	for _, tc := range cases {
		w := storageRequest(t, srv, http.MethodPost, "/quote", tc.body, jsonHeader)
		status, code, description := storageCodedError(t, w)
		if w.Code != tc.status || status != "error" || code != tc.code || description == "" {
			t.Errorf("%s: %d %s, want %d %s", tc.name, w.Code, w.Body.String(), tc.status, tc.code)
		}
		requireCORS(t, w, tc.name)
	}
	if st := store.Status(); st.Reserved != 0 || st.Used != 0 {
		t.Fatalf("quotes changed the accounting: %+v", st)
	}

	full, _ := newStorageTestStore(t, func(o *storage.Options) { o.MaxBytes = 1000 })
	srv.SetStorage(full, full.Options())
	w := storageRequest(t, srv, http.MethodPost, "/quote", `{"fileSize":1001,"retentionPeriod":60}`, jsonHeader)
	if _, code, _ := storageCodedError(t, w); w.Code != http.StatusInsufficientStorage || code != "ERR_STORAGE_FULL" {
		t.Fatalf("over the cap = %d %s, want 507 ERR_STORAGE_FULL", w.Code, w.Body.String())
	}
	floor, _ := newStorageTestStore(t, func(o *storage.Options) {
		o.FreeBytes = func(string) (int64, error) { return o.MinFreeBytes + 100, nil }
	})
	srv.SetStorage(floor, floor.Options())
	w = storageRequest(t, srv, http.MethodPost, "/quote", `{"fileSize":101,"retentionPeriod":60}`, jsonHeader)
	if _, code, _ := storageCodedError(t, w); w.Code != http.StatusInsufficientStorage || code != "ERR_STORAGE_FULL" {
		t.Fatalf("at the floor = %d %s, want 507 ERR_STORAGE_FULL", w.Code, w.Body.String())
	}
}

func decodeStrict(raw []byte, v any) error {
	return json.Unmarshal(raw, v)
}

// GET /cdn/{objectID} serves the stored bytes with Range requests, the stored
// type, CORS that allows Range and exposes Content-Range, and the bytes-served
// counter. An unknown, malformed or expired ID is the same 404.
func TestCDNServesRangesWithCORS(t *testing.T) {
	store, clock := newStorageTestStore(t, nil)
	srv := testServer(t)
	srv.SetStorage(store, store.Options())
	data := []byte("0123456789abcdefghijklmnopqrstuvwxyz")
	obj := putStorageFile(t, store, "02aa", "text/plain", data, 60)
	before := counters.Default.Operator().Families["storage_bytes_served"].Total

	full := storageRequest(t, srv, http.MethodGet, "/cdn/"+obj.ID, "", nil)
	if full.Code != http.StatusOK || full.Body.String() != string(data) || full.Header().Get("Content-Type") != "text/plain" {
		t.Fatalf("full GET = %d %q type %q", full.Code, full.Body.String(), full.Header().Get("Content-Type"))
	}
	if full.Header().Get("Accept-Ranges") != "bytes" || full.Header().Get("X-Content-Type-Options") != "nosniff" ||
		full.Header().Get("Content-Security-Policy") != "sandbox" {
		t.Fatalf("full GET headers = %v", full.Header())
	}
	requireCORS(t, full, "GET /cdn")

	part := storageRequest(t, srv, http.MethodGet, "/cdn/"+obj.ID, "", map[string]string{"Range": "bytes=10-15"})
	if part.Code != http.StatusPartialContent || part.Body.String() != "abcdef" {
		t.Fatalf("range GET = %d %q, want 206 abcdef", part.Code, part.Body.String())
	}
	if got := part.Header().Get("Content-Range"); got != "bytes 10-15/"+strconv.Itoa(len(data)) {
		t.Fatalf("Content-Range = %q", got)
	}
	suffix := storageRequest(t, srv, http.MethodGet, "/cdn/"+obj.ID, "", map[string]string{"Range": "bytes=-4"})
	if suffix.Code != http.StatusPartialContent || suffix.Body.String() != "wxyz" {
		t.Fatalf("suffix range = %d %q", suffix.Code, suffix.Body.String())
	}
	bad := storageRequest(t, srv, http.MethodGet, "/cdn/"+obj.ID, "", map[string]string{"Range": "bytes=100-200"})
	if bad.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("unsatisfiable range = %d", bad.Code)
	}
	head := storageRequest(t, srv, http.MethodHead, "/cdn/"+obj.ID, "", nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 || head.Header().Get("Content-Length") != strconv.Itoa(len(data)) {
		t.Fatalf("HEAD = %d len %d headers %v", head.Code, head.Body.Len(), head.Header())
	}
	served := counters.Default.Operator().Families["storage_bytes_served"].Total - before
	if want := uint64(len(data) + 6 + 4); served != want {
		t.Fatalf("storage_bytes_served grew by %d, want %d", served, want)
	}

	preflight := storageRequest(t, srv, http.MethodOptions, "/cdn/"+obj.ID, "", map[string]string{
		"Origin": "https://app.example", "Access-Control-Request-Method": "GET", "Access-Control-Request-Headers": "Range",
	})
	if preflight.Code != http.StatusNoContent || preflight.Header().Get("Access-Control-Allow-Origin") != "*" ||
		!containsFold(preflight.Header().Get("Access-Control-Allow-Headers"), "Range") ||
		!containsFold(preflight.Header().Get("Access-Control-Expose-Headers"), "Content-Range") {
		t.Fatalf("preflight = %d %v", preflight.Code, preflight.Header())
	}

	for _, id := range []string{"1111111111111111111111", "not-an-id", "0OIl"} {
		w := storageRequest(t, srv, http.MethodGet, "/cdn/"+id, "", nil)
		if _, code, _ := storageCodedError(t, w); w.Code != http.StatusNotFound || code != "ERR_NOT_FOUND" {
			t.Fatalf("unknown %q = %d %s", id, w.Code, w.Body.String())
		}
		requireCORS(t, w, "unknown id")
	}
	clock.Advance(61 * time.Minute)
	expired := storageRequest(t, srv, http.MethodGet, "/cdn/"+obj.ID, "", nil)
	if _, code, _ := storageCodedError(t, expired); expired.Code != http.StatusNotFound || code != "ERR_NOT_FOUND" {
		t.Fatalf("expired = %d %s, want the same 404", expired.Code, expired.Body.String())
	}
}

// With storage off every storage route answers the canonical error shape with
// ERR_STORAGE_DISABLED and CORS, preflights included: /quote with 200 (as the
// stub it replaces), /cdn with 404. /find and /list are covered over BRC-31.
func TestStorageRoutesWhenDisabled(t *testing.T) {
	srv := testServer(t)
	for _, tc := range []struct {
		method, path, body string
		status             int
	}{
		{http.MethodPost, "/quote", `{"fileSize":1,"retentionPeriod":60}`, http.StatusOK},
		{http.MethodGet, "/cdn/1111111111111111111111", "", http.StatusNotFound},
	} {
		w := storageRequest(t, srv, tc.method, tc.path, tc.body, nil)
		if status, code, _ := storageCodedError(t, w); w.Code != tc.status || status != "error" || code != "ERR_STORAGE_DISABLED" {
			t.Errorf("%s %s = %d %s", tc.method, tc.path, w.Code, w.Body.String())
		}
		requireCORS(t, w, tc.path)
		preflight := storageRequest(t, srv, http.MethodOptions, tc.path, "", map[string]string{
			"Origin": "https://app.example", "Access-Control-Request-Method": tc.method,
		})
		if preflight.Code != http.StatusNoContent {
			t.Errorf("preflight %s = %d", tc.path, preflight.Code)
		}
		requireCORS(t, preflight, "preflight "+tc.path)
	}
}

func containsFold(list, item string) bool {
	for _, part := range strings.Split(list, ",") {
		if strings.EqualFold(strings.TrimSpace(part), item) {
			return true
		}
	}
	return false
}
