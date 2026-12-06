package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/storage"
)

// The customer price is read wherever a client or the operator looks for the
// storage terms: the capacity read (GET /admin/storage), the public service
// listing, and the doctor, which reports the rate and notes a price of 0 (the
// operator's explicit subsidy) as ok, never as a warning. The unit is the
// setting's: satoshis per gigabyte per 30-day month.
func TestStoragePriceShowsInCapacityReadServiceListingAndDoctor(t *testing.T) {
	for _, rate := range []int64{0, 250_000} {
		srv := testServerWithConfig(t, func(cfg *ServerConfig) { cfg.PublicURL = "https://node.invalid" })
		store, _ := newStorageTestStore(t, func(o *storage.Options) {
			o.PricePerGBMonthSats = rate
			o.FreeBytes = func(string) (int64, error) { return 100 * storageTestGiB, nil }
		})
		srv.SetStorage(store, store.Options())
		operator := map[string]string{"Authorization": "Bearer test-token"}
		read := storageRequest(t, srv, http.MethodGet, "/admin/storage", "", operator)
		var capacity map[string]any
		if err := json.Unmarshal(read.Body.Bytes(), &capacity); read.Code != http.StatusOK || err != nil {
			t.Fatalf("rate %d: capacity read = %d %s", rate, read.Code, read.Body.String())
		}
		if capacity["price_per_gb_month_sats"] != float64(rate) {
			t.Fatalf("rate %d: capacity read price = %v, want %d", rate, capacity["price_per_gb_month_sats"], rate)
		}
		listing, _ := srv.publicServices()["storage"].(map[string]any)
		if listing["enabled"] != true || listing["price_per_gb_month_sats"] != rate {
			t.Fatalf("rate %d: service listing = %#v, want price_per_gb_month_sats %d", rate, listing, rate)
		}
		results := srv.adminDoctorStorageResults()
		price := doctorResultByID(t, results, "storage.price_zero")
		if price.Status != doctor.StatusOK || price.Fields["price_per_gb_month_sats"] != rate {
			t.Fatalf("rate %d: doctor price result = %+v, want ok carrying the rate", rate, price)
		}
		for _, result := range results {
			if result.Status != doctor.StatusOK {
				t.Fatalf("rate %d: %s = %s, want every storage check ok", rate, result.ID, result.Status)
			}
		}
	}
	// A node with storage off still reports the setting it would charge.
	if off := storage.StatusWithoutStore(storage.Options{PricePerGBMonthSats: 7}); off.Enabled || off.PricePerGBMonthSats != 7 {
		t.Fatalf("storage off capacity read = %+v, want the price setting", off)
	}
}
