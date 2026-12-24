package main

import (
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// An imported mint whose name was removed is published exactly as minted at
// once, whether or not its withdrawal can be built yet. The withdrawal
// follows once it can be funded and has settled, and goes to the tracker
// that took the import and to the trackers the node publishes to now:
// v3.10.1 did not keep the list of trackers that already took the mint.
func TestImportedMintWithAppliedRemovalPublishesBeforeItsWithdrawal(t *testing.T) {
	f := newRetentionFixture(t, true)
	f.boot(0)
	const name = "tm_neutral"
	tagged, err := f.adv.CreateAdvertisements([]*advertiser.AdvertisementData{{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: name}})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := transaction.NewTransactionFromBEEF(tagged.Beef)
	if err != nil {
		t.Fatal(err)
	}
	writeLegacyPublicationFixture(t, f.root, tagged, overlay.ProtocolSHIP, []string{"https://tracker.example"}, time.Now())
	f.admin(http.MethodDelete, "/admin/topics/"+name)
	f.boot(0)

	actions := f.chosenActions()
	trackers := publicationTrackers{ship: []string{"https://tracker.example", "https://later.example"}}
	actions.trackers = trackers
	f.adv.Automatic = actions
	f.eng.Advertiser = retainDeclaredAdverts(limitedAdvertiser{Advertiser: f.adv}, f.root, hostedAdvertNames(f.eng), &f.bootErr)
	retention := advertRetentionFor(f.eng.Advertiser)
	logger := newFederationTestLogger()
	retention.pruneRemovals(t.Context(), logger)
	removals, err := operations.ReadAdvertRemovals(f.dir)
	if err != nil || len(removals) != 1 {
		t.Errorf("import lost coverage of its applied removal: %v, %v", removals, err)
	}

	p := actions.poster.(*nodepost.Poster)
	n := &nodeRuntime{cfg: newAdvertFixtureConfig(f.root, f.adv.HostingURL), logger: logger, v3Eng: f.eng,
		shipStore: f.ship, slapStore: f.slap, anvilStore: f.store, nodePoster: p}
	n.wireAdminAdvertisements(f.adv.Wallet, nil, nil)
	t.Cleanup(n.close)
	// No proof yet, so no withdrawal can be built; the import publishes anyway.
	if err := actions.retryDelivery(t.Context(), f.eng, nil, logger); err != nil || f.deliveries != 1 || f.wallet.revokes != 0 {
		t.Fatalf("before proof: %d sends, %d withdrawals, err %v", f.deliveries, f.wallet.revokes, err)
	}
	f.assertAdvert(overlay.ProtocolSHIP, name, true)
	if entries := automaticTestEntries(t, actions); len(entries) != 0 {
		t.Fatalf("the published import stayed journaled: %+v", entries)
	}
	f.wallet.keepProofFixture(tx)
	if err := syncChosenAdvertisements(t.Context(), f.eng, f.eng.Advertiser, publicationPlan{}, trackers); err != nil {
		t.Fatal(err)
	}
	entries := automaticTestEntries(t, actions)
	if len(entries) != 1 || entries[0].Kind != nodepost.AutomaticWithdrawal ||
		!slices.Equal(entries[0].Intent.Outpoints, []string{(transaction.Outpoint{Txid: *tx.TxID()}).String()}) ||
		len(entries[0].Trackers) != 2 || entries[0].Trackers[0].URL != "https://tracker.example" ||
		entries[0].Trackers[1].URL != "https://later.example" ||
		f.deliveries != 1 || f.wallet.revokes != 1 {
		t.Fatalf("after proof: %+v, %d sends, %d withdrawals", entries, f.deliveries, f.wallet.revokes)
	}
	f.settleChosen(p)
	if err := actions.retryDelivery(t.Context(), f.eng, nil, logger); err != nil {
		t.Fatal(err)
	}
	if f.deliveries != 3 || f.wallet.revokes != 1 || len(automaticTestEntries(t, actions)) != 0 {
		t.Fatalf("withdrawal delivery: %d sends, %d withdrawals", f.deliveries, f.wallet.revokes)
	}
	f.assertAdvert(overlay.ProtocolSHIP, name, false)
}
