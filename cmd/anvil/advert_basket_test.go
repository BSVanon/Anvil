package main

import (
	"testing"

	"github.com/BSVanon/Anvil/internal/storage"
	anvilwallet "github.com/BSVanon/Anvil/internal/wallet"
)

// The wallet summary names the advert basket by its own copy of the string
// (internal/wallet cannot import internal/storage). The two must not drift.
func TestAdvertBasketMatchesStorage(t *testing.T) {
	if anvilwallet.AdvertBasket != storage.UHRPAdvertBasket {
		t.Fatalf("wallet summary advert basket %q, storage mints into %q", anvilwallet.AdvertBasket, storage.UHRPAdvertBasket)
	}
}
