package main

import (
	"log/slog"
	"reflect"
	"testing"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestDefaultPublicationRevokesAtMintLimit(t *testing.T) {
	const domain = "https://node.example"
	seed := newAdvertSeed(t)
	var revokes [][]transaction.Outpoint
	adv := seed.node(domain, &revokes)
	surplus := seed.mint(adv, overlay.ProtocolSHIP, "tm_keep")
	seed.mint(adv, overlay.ProtocolSHIP, "tm_keep")
	retired := seed.mint(adv, overlay.ProtocolSHIP, "tm_removed")
	eng := seedEngine(adv, domain, []string{"tm_keep", "tm_new"}, nil)
	eng.Storage = seed.store
	state := goodneighbour.NewState(goodneighbour.Limits{AdvertMintsPerDay: 1}, nil)
	if state.ReserveAdverts(2) || !state.AdvertLimitTripped() {
		t.Fatal("fixture did not trip advert limit")
	}
	limited := limitChosenAdvertiser(adv, state).(limitedAdvertiser)
	limited.create = func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
		t.Error("a tripped mint limit allowed a mint")
		return overlay.TaggedBEEF{}, nil
	}
	if _, err := limited.CreateAdvertisements([]*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_new"}}); err == nil {
		t.Error("a smaller request after the trip was accepted")
	}
	eng.Advertiser = limited
	// The fixture refuses the spends after recording their inputs.
	_ = syncAdvertisementsOnce(t.Context(), eng, slog.Default(), state)
	if len(revokes) != 2 || !reflect.DeepEqual(revokes[0], []transaction.Outpoint{retired}) ||
		!reflect.DeepEqual(revokes[1], []transaction.Outpoint{surplus}) {
		t.Fatalf("revoke batches = %v, want removed then surplus", revokes)
	}
}
