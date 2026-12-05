package main

import (
	"log"
	"math"
	"strings"

	"github.com/BSVanon/Anvil/internal/storage"
)

// openStorage opens the storage host's store at <data_dir>/storage when
// [storage] is enabled, or returns nil when it is off (the storage routes
// then answer ERR_STORAGE_DISABLED). The options are returned either way so
// the capacity read can report the settings. The store closes after the API
// server, which is registered later and so cleaned up first. A cap larger
// than the disk does not stop the node: uploads are refused at the floor,
// and the doctor warns.
func (rt *nodeRuntime) openStorage() (*storage.Store, storage.Options) {
	opts := storage.OptionsFromConfig(rt.cfg)
	if !opts.Enabled {
		return nil, opts
	}
	store, err := storage.Open(opts)
	if err != nil {
		log.Fatalf("storage: %v", err)
	}
	rt.addCleanup(func() { _ = store.Close() })
	return store, opts
}

// endpointPricesWithStorage lists POST /upload and POST /renew among the
// payment gate's endpoint prices when storage is on and
// storage.price_per_gb_month_sats is above 0, so the gate exists on a node
// whose other routes are free. Each is listed at the advert floor, the least
// a customer upload or renewal costs; the handlers price every request from
// its size and retention above that (internal/api/storage_paid.go). A price
// of 0 is the operator's subsidy and lists nothing. prices is left as it is.
func endpointPricesWithStorage(prices map[string]int, opts storage.Options, publicURL string) map[string]int {
	out := make(map[string]int, len(prices)+2)
	for path, price := range prices {
		out[path] = price
	}
	if !opts.Enabled || opts.PricePerGBMonthSats <= 0 {
		return out
	}
	floor := storage.AdvertFeeFloor(strings.TrimRight(publicURL, "/"))
	if floor > math.MaxInt32 {
		floor = math.MaxInt32
	}
	out["/upload"], out["/renew"] = int(floor), int(floor)
	return out
}
