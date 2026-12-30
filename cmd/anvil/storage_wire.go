package main

import (
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/BSVanon/Anvil/internal/api"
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
		if _, err := os.Stat(filepath.Join(rt.cfg.Node.DataDir, storage.DirName)); os.IsNotExist(err) {
			return nil, opts
		} else if err != nil {
			fatalError("host storage directory inspection failed. Check node.data_dir", err)
		}
		store, err := storage.Open(opts)
		if err != nil {
			fatalError("host storage open failed. Check node.data_dir and storage settings", err)
		}
		if _, err := store.ExpireObjects(); err != nil {
			_ = store.Close()
			fatalError("host storage expiry failed. Check node.data_dir", err)
		}
		if store.UnexpiredFileCount() == 0 {
			_ = store.Close()
			return nil, opts
		}
		rt.addCleanup(func() { _ = store.Close() })
		return store, opts
	}
	store, err := storage.Open(opts)
	if err != nil {
		fatalError("host storage open failed. Check node.data_dir and storage settings", err)
	}
	rt.addCleanup(func() { _ = store.Close() })
	return store, opts
}

// storagePublicURL is node.public_url as the storage prices and the advert use
// it: trailing slashes trimmed once, where the config is read, so the catalog
// and gate minimum and the handlers' price floor come from one URL.
func storagePublicURL(publicURL string) string { return strings.TrimRight(publicURL, "/") }

// endpointPricesWithStorage lists the handler-priced storage routes (POST
// /upload and POST /renew, api.HandlerPricedPaths) among the payment gate's
// endpoint prices when storage is on and storage.price_per_gb_month_sats is
// above 0, so the gate exists on a node whose other routes are free. Each is
// listed at the advert floor, the least a customer upload or renewal costs,
// and the x402 catalog shows it as a minimum; the handlers price every
// request from its size and retention above that
// (internal/api/storage_paid.go), so an operator's own endpoint price for
// these routes is not what they charge and is replaced by the floor. A price
// of 0 is the operator's subsidy and lists nothing. prices is left as it is.
func endpointPricesWithStorage(prices map[string]int, opts storage.Options, publicURL string) map[string]int {
	handlerPriced := api.HandlerPricedPaths()
	out := make(map[string]int, len(prices)+len(handlerPriced))
	for path, price := range prices {
		out[path] = price
	}
	if !opts.Enabled || opts.PricePerGBMonthSats <= 0 {
		return out
	}
	floor := storage.AdvertFeeFloor(storagePublicURL(publicURL))
	if floor > math.MaxInt32 {
		floor = math.MaxInt32
	}
	for _, path := range handlerPriced {
		out[path] = int(floor)
	}
	return out
}
