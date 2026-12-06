package api

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/storage"
)

// The handler's price floor comes from the same normalized public URL as the
// catalog and gate minimum (cmd/anvil storagePublicURL): a trailing slash
// does not move it.
func TestStorageHandlerFloorIgnoresTrailingSlashInPublicURL(t *testing.T) {
	const base = "https://anvil.example"
	if storage.AdvertFeeFloor(base) == storage.AdvertFeeFloor(base+"/") {
		t.Fatal("the probe URL does not cross a fee-rounding boundary")
	}
	store, _ := newStorageTestStore(t, func(o *storage.Options) { o.PricePerGBMonthSats = 100000 })
	srv := testServer(t)
	srv.publicURL = base + "/"
	srv.SetStorage(store, store.Options())
	if got, want := srv.storageInstalled().pricer.Floor, storage.AdvertFeeFloor(strings.TrimRight(base, "/")); got != want {
		t.Fatalf("handler floor = %d, want %d", got, want)
	}
}
