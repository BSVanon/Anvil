package api

import (
	"strings"
	"testing"

	filestorage "github.com/BSVanon/Anvil/internal/storage"
)

// A priced storage node lists POST /upload and POST /renew in
// /.well-known/x402 as handler-priced routes: the price shown is the advert
// floor the gate lists for them (cmd/anvil sets it), marked as the least a
// request costs rather than a fixed price, with a note that each request is
// priced by its handler. A subsidized node (price 0) and a node without
// storage list neither.
func TestX402CatalogListsStorageRoutesAsHandlerPriced(t *testing.T) {
	floor := int(filestorage.AdvertFeeFloor("https://storage.invalid"))
	priced := newPaidStorageFixture(t, 100000)
	listed := discoveryEndpoints(t, priced.srv)
	for _, path := range HandlerPricedPaths() {
		key := "POST " + path
		entry, ok := listed[key]
		if !ok || int(entry.Price) != floor || !entry.Varies || !entry.Minimum || !strings.Contains(entry.Note, "least") {
			t.Errorf("%s = %+v (listed %v), want the floor %d as a minimum, price_varies and a handler-priced note", key, entry, ok, floor)
		}
		if !priceMayVary(path) {
			t.Errorf("%s is handler-priced but priceMayVary says its price is fixed", path)
		}
	}
	if got := strings.Join(HandlerPricedPaths(), " "); got != "/renew /upload" {
		t.Fatalf("handler-priced paths = %q, want the storage upload and renewal", got)
	}
	for name, srv := range map[string]*Server{"subsidized": newPaidStorageFixture(t, 0).srv, "no storage": catalogServer(t, true)} {
		for key := range discoveryEndpoints(t, srv) {
			if key == "POST /upload" || key == "POST /renew" {
				t.Errorf("%s node lists %s, which it does not charge for", name, key)
			}
		}
	}
}
