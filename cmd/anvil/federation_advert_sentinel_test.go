package main

import (
	"context"
	"reflect"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// nothingSpendable answers every revoke with the no-spendable sentinel.
type nothingSpendable struct{ *federation.Advertiser }

func (nothingSpendable) RevokeAdvertisements([]*advertiser.Advertisement) (overlay.TaggedBEEF, error) {
	return overlay.TaggedBEEF{}, federation.ErrNoSpendableAdvertisements
}

type nothingSpendableChosen struct{ *chosenRecordingAdvertiser }

func (nothingSpendableChosen) RevokeAdvertisements([]*advertiser.Advertisement) (overlay.TaggedBEEF, error) {
	return overlay.TaggedBEEF{}, federation.ErrNoSpendableAdvertisements
}

// The surplus step treats "nothing to spend" as nothing to do: no error and no
// submission (the seeded engine has no storage, so a submit would fail).
func TestSurplusStepTreatsNoSpendableAsNothingToDo(t *testing.T) {
	const domain = "https://node.example"
	seed := newAdvertSeed(t)
	var revokes [][]transaction.Outpoint
	own := seed.node(domain, &revokes)
	seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	eng := seedEngine(own, domain, []string{"tm_alpha"}, nil)
	eng.Advertiser = nothingSpendable{own}
	if err := revokeSurplusAdvertisements(context.Background(), eng, nil); err != nil {
		t.Fatalf("surplus step error = %v, want nil", err)
	}
}

// The publish_topics path likewise builds no transaction and reports no error.
func TestChosenPathTreatsNoSpendableAsNothingToDo(t *testing.T) {
	rec := &chosenRecordingAdvertiser{current: map[overlay.Protocol][]*advertiser.Advertisement{
		overlay.ProtocolSHIP: {{Protocol: overlay.ProtocolSHIP, TopicOrService: "tm_old"}},
	}}
	transactions, err := chosenAdvertisementTransactions(nothingSpendableChosen{rec}, publicationPlan{})
	if err != nil || len(transactions) != 0 {
		t.Fatalf("tx=%d err=%v, want none and no error", len(transactions), err)
	}
}

// The production wrapper keeps the surplus finder, and answers as the wrapped
// advertiser does.
func TestLimitedAdvertiserSurplusMatchesTheWrapped(t *testing.T) {
	seed := newAdvertSeed(t)
	var revokes [][]transaction.Outpoint
	own := seed.node("https://node.example", &revokes)
	seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	seed.mint(own, overlay.ProtocolSHIP, "tm_alpha")
	var wrapped advertiser.Advertiser = limitedAdvertiser{Advertiser: own}
	finder, ok := wrapped.(federation.SurplusFinder)
	if !ok {
		t.Fatal("limitedAdvertiser does not satisfy federation.SurplusFinder")
	}
	hosted := func(string) bool { return true }
	want, err := own.SurplusAdvertisements(overlay.ProtocolSHIP, hosted)
	if err != nil || len(want) != 2 {
		t.Fatalf("wrapped surplus = %d, %v; want 2", len(want), err)
	}
	got, err := finder.SurplusAdvertisements(overlay.ProtocolSHIP, hosted)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("wrapper surplus = %v, %v; want %v", got, err, want)
	}
}
