package api

import (
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/storage"
)

// quoteStorage answers POST /quote for size and retention, failing the test
// on anything but 200 {quote}.
func quoteStorage(t *testing.T, srv *Server, size, retention string) int64 {
	t.Helper()
	w := storageRequest(t, srv, http.MethodPost, "/quote", `{"fileSize":`+size+`,"retentionPeriod":`+retention+`}`,
		map[string]string{"Content-Type": "application/json"})
	var quote struct {
		Quote *int64 `json:"quote"`
	}
	if err := decodeStrict(w.Body.Bytes(), &quote); w.Code != http.StatusOK || err != nil || quote.Quote == nil {
		t.Fatalf("quote %s/%s = %d %s (%v), want 200 {quote}", size, retention, w.Code, w.Body.String(), err)
	}
	return *quote.Quote
}

// POST /quote prices bytes times retention at storage.price_per_gb_month_sats
// (a gigabyte is 10^9 bytes, a month 43200 minutes, rounded up), never under
// the advert's fee floor; a rate of 0 is the operator's subsidy and quotes 0.
func TestStorageQuotePricesBytesTimesRetentionWithFloor(t *testing.T) {
	store, _ := newStorageTestStore(t, func(o *storage.Options) {
		o.MaxBytes, o.MaxObjectBytes, o.PricePerGBMonthSats = 4_000_000_000, 2_000_000_000, 100000
	})
	srv := testServer(t)
	srv.publicURL = "https://storage.invalid"
	srv.SetStorage(store, store.Options())
	floor := storage.AdvertFeeFloor(srv.publicURL)

	if got := quoteStorage(t, srv, "1000000000", "43200"); got != 100000 {
		t.Fatalf("1 GB for a month = %d, want 100000", got)
	}
	if got := quoteStorage(t, srv, "1000000000", "86400"); got != 200000 {
		t.Fatalf("1 GB for two months = %d, want 200000", got)
	}
	if got := quoteStorage(t, srv, "2000000000", "43201"); got != 200005 {
		t.Fatalf("2 GB for a month and a minute = %d, want 200005 (rounded up)", got)
	}
	if got := quoteStorage(t, srv, "1024", "60"); got != floor || floor <= 1 {
		t.Fatalf("small file = %d, want the advert fee floor %d", got, floor)
	}

	free, _ := newStorageTestStore(t, func(o *storage.Options) { o.PricePerGBMonthSats = 0 })
	srv.SetStorage(free, free.Options())
	if got := quoteStorage(t, srv, "1024", "60"); got != 0 {
		t.Fatalf("subsidized quote = %d, want 0", got)
	}
}
