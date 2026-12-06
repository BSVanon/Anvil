package main

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/storage"
)

// A trailing slash on node.public_url does not move the floor the catalog
// and gate list: it is the floor of the one normalized URL the handlers use.
func TestEndpointPricesWithStorageFloorIgnoresTrailingSlash(t *testing.T) {
	const base = "https://anvil.example"
	if storage.AdvertFeeFloor(base) == storage.AdvertFeeFloor(base+"/") {
		t.Fatal("the probe URL does not cross a fee-rounding boundary")
	}
	if got := storagePublicURL(base + "//"); got != base {
		t.Fatalf("storagePublicURL = %q, want %q", got, base)
	}
	priced := endpointPricesWithStorage(nil, storage.Options{Enabled: true, PricePerGBMonthSats: 100000}, storagePublicURL(base+"/"))
	if want := int(storage.AdvertFeeFloor(base)); priced["/upload"] != want || priced["/renew"] != want {
		t.Fatalf("catalog floor = %v, want %d", priced, want)
	}
}

// A storage node that charges lists POST /upload and POST /renew among the
// gate's endpoint prices at the advert floor, so the payment gate exists on a
// node whose other routes are free and the storage handlers can price each
// request above it. Storage off, or the price 0 (the operator's subsidy),
// lists nothing, and the operator's own endpoint prices stay as set.
func TestEndpointPricesWithStorageListsPaidRoutesAtFloor(t *testing.T) {
	publicURL := "https://node.invalid"
	floor := int(storage.AdvertFeeFloor(publicURL))
	if floor <= 1 {
		t.Fatalf("advert floor = %d", floor)
	}
	own := map[string]int{"/data": 3}
	priced := endpointPricesWithStorage(own, storage.Options{Enabled: true, PricePerGBMonthSats: 100000}, publicURL)
	if priced["/upload"] != floor || priced["/renew"] != floor || priced["/data"] != 3 || len(priced) != 3 {
		t.Fatalf("priced = %v, want /upload and /renew at %d beside /data", priced, floor)
	}
	if _, listed := own["/upload"]; listed {
		t.Fatal("the operator's own map was changed")
	}
	// The listed routes are the ones the x402 catalog classes as handler-priced
	// (the price it lists is a minimum, not a fixed price), and no others.
	handlerPriced := api.HandlerPricedPaths()
	if len(handlerPriced) != len(priced)-len(own) {
		t.Fatalf("handler-priced paths %v, want one per storage entry in %v", handlerPriced, priced)
	}
	for _, path := range handlerPriced {
		if priced[path] != floor {
			t.Fatalf("%s = %d, want the floor %d as the handler-priced minimum", path, priced[path], floor)
		}
	}
	for name, opts := range map[string]storage.Options{
		"storage off":    {Enabled: false, PricePerGBMonthSats: 100000},
		"subsidized":     {Enabled: true, PricePerGBMonthSats: 0},
		"operator price": {Enabled: true, PricePerGBMonthSats: 100000},
	} {
		own := map[string]int{"/upload": 1}
		got := endpointPricesWithStorage(own, opts, publicURL)
		if name == "operator price" {
			if got["/upload"] != floor || got["/renew"] != floor {
				t.Fatalf("%s: %v, want the floor to replace an operator price under it", name, got)
			}
			continue
		}
		if len(got) != 1 || got["/upload"] != 1 {
			t.Fatalf("%s: %v, want only the operator's own entry", name, got)
		}
	}
}
