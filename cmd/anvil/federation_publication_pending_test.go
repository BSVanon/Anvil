package main

import (
	"context"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// A restart with a delivery that keeps failing must still count duplicate own
// adverts: reconciliation runs even while the ledger has unsubmitted entries,
// and no new transaction is built meanwhile.
func TestChosenPathReconcilesWhileDeliveryIsPending(t *testing.T) {
	const domain = "https://node.example"
	seed := newAdvertSeed(t)
	var revokes [][]transaction.Outpoint
	adv := seed.node(domain, &revokes)
	seed.mint(adv, overlay.ProtocolSHIP, "tm_alpha")
	seed.mint(adv, overlay.ProtocolSHIP, "tm_alpha")

	// The engine has no topic manager, so the local submit of the ledger entry
	// keeps failing.
	eng := &engine.Engine{Storage: seed.store, Advertiser: adv}
	ledger, err := publication.Open(t.TempDir(), nil, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	tx := transaction.NewTransaction()
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.Add(overlay.TaggedBEEF{Beef: raw, Topics: []string{"tm_ship"}}, overlay.ProtocolSHIP, []string{"https://tracker.example"}); err != nil {
		t.Fatal(err)
	}

	state := goodneighbour.NewState(goodneighbour.Limits{}, nil)
	plan := publicationPlan{ship: []string{"tm_alpha"}}
	err = syncChosenAdvertisements(context.Background(), eng, adv, plan, publicationTrackers{}, ledger, newChosenMintGate(state, nil))
	if err == nil {
		t.Fatal("the failing delivery was not reported")
	}
	if n, _ := ledger.UnsubmittedCount(); n != 1 {
		t.Fatalf("unsubmitted = %d, want 1 (delivery must keep failing)", n)
	}
	if len(revokes) != 0 {
		t.Fatalf("revoke built while a delivery was pending: %v", revokes)
	}
	if got := state.Snapshot().DuplicateAdverts; got != 1 {
		t.Fatalf("duplicate adverts with a pending delivery = %d, want 1", got)
	}
}
