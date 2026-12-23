package main

import (
	"context"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// A restart with a delivery that keeps failing must still count duplicate own
// adverts: reconciliation runs even while the journal has unsubmitted entries.
// The pending entry is a readable import, which blocks only its own names, so
// the duplicate's withdrawal is still built.
func TestChosenPathReconcilesWhileDeliveryIsPending(t *testing.T) {
	const domain = "https://node.example"
	seed := newAdvertSeed(t)
	var revokes [][]transaction.Outpoint
	adv := seed.node(domain, &revokes)
	first := seed.mint(adv, overlay.ProtocolSHIP, "tm_alpha")
	second := seed.mint(adv, overlay.ProtocolSHIP, "tm_alpha")

	// The engine has no topic manager, so the local submit of the journal entry
	// keeps failing.
	eng := &engine.Engine{Storage: seed.store, Advertiser: adv}
	dir := t.TempDir()
	p := nodepost.Open(dir, 0, nodepost.Dependencies{})
	tagged, err := adv.CreateAdvertisements([]*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_pending"}})
	if err != nil {
		t.Fatal(err)
	}
	adv.Automatic = openAutomaticAdverts(dir, p, nil, nil, advertFundingProofs{})
	writeLegacyPublicationFixture(t, dir, tagged, "SHIP", []string{"https://tracker.example"}, time.Now())
	if err := p.MigrateLegacyDelivery(); err != nil {
		t.Fatal(err)
	}

	state := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	plan := publicationPlan{ship: []string{"tm_alpha"}}
	err = syncChosenAdvertisements(context.Background(), eng, adv, plan, publicationTrackers{}, newChosenMintGate(state, nil))
	if err == nil {
		t.Fatal("the failing delivery was not reported")
	}
	entries, err := p.Entries()
	if err != nil || len(entries) == 0 || entries[0].Kind != nodepost.LegacyDelivery || entries[0].LocalAdmitted {
		t.Fatalf("expected the import still waiting for admission, got %d entries (%v)", len(entries), err)
	}
	if len(revokes) != 1 || len(revokes[0]) != 1 || revokes[0][0] != first && revokes[0][0] != second {
		t.Fatalf("an unrelated pending import blocked the duplicate's withdrawal: %v", revokes)
	}
	if got := state.Snapshot().DuplicateAdverts; got != 1 {
		t.Fatalf("duplicate adverts with a pending delivery = %d, want 1", got)
	}
}
