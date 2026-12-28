package main

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

type advertNamesWallet struct {
	wallet.Interface
	calls [][]wallet.CreateActionOutput
}

func (w *advertNamesWallet) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	w.calls = append(w.calls, args.Outputs)
	tx := transaction.NewTransaction()
	for _, out := range args.Outputs {
		tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes(out.LockingScript), Satoshis: out.Satoshis})
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	body, err := beef.Bytes()
	return &wallet.CreateActionResult{Tx: body}, err
}

func TestLimitedAdvertiserWalletReceivesEligibleOutputsInOrder(t *testing.T) {
	w := &advertNamesWallet{Interface: newFederationTestWallet(t)}
	raw := federation.NewAdvertiser(w, "https://node.example", nil, nil, nil)
	limited := limitedAdvertiser{Advertiser: raw}
	first := &advertiser.AdvertisementData{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: "ls_first"}
	last := &advertiser.AdvertisementData{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_last"}
	baseline, err := raw.CreateAdvertisements([]*advertiser.AdvertisementData{first, last})
	if err != nil {
		t.Fatal(err)
	}
	w.calls = nil
	mixed := []*advertiser.AdvertisementData{
		first, {Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_x1"}, last,
		{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: "ls_x1"},
	}
	got, err := limited.CreateAdvertisements(mixed)
	if err != nil || len(w.calls) != 1 {
		t.Fatalf("mixed mint: wallet calls=%d, err=%v", len(w.calls), err)
	}
	if len(w.calls[0]) != 2 {
		t.Fatalf("mixed mint: wallet outputs=%d, want 2", len(w.calls[0]))
	}
	for i, want := range []*advertiser.AdvertisementData{first, last} {
		ad, err := federation.ParseAdvertisement(script.NewFromBytes(w.calls[0][i].LockingScript))
		if err != nil || ad.Protocol != want.Protocol || ad.TopicOrService != want.TopicOrServiceName {
			t.Errorf("wallet output %d: advert=%v, err=%v, want %v", i, ad, err, want)
		}
	}
	if !bytes.Equal(got.Beef, baseline.Beef) || !slices.Equal(slices.Sorted(slices.Values(got.Topics)), slices.Sorted(slices.Values(baseline.Topics))) {
		t.Fatal("mixed mint differs from the eligible-only BEEF or topic set")
	}
}

func TestLimitedAdvertiserSkipsNilMintItem(t *testing.T) {
	limited := limitedAdvertiser{}
	if _, err := limited.CreateAdvertisements([]*advertiser.AdvertisementData{nil}); !errors.Is(err, errAdvertNotAdvertisable) {
		t.Fatalf("nil-only batch: %v", err)
	}
}

func TestLimitedAdvertiserRollsBackFailureAndCommitsSuccess(t *testing.T) {
	reserved, committed, rolledBack := 0, 0, 0
	wantErr := errors.New("mint failed")
	limited := limitedAdvertiser{
		reserve:  func(n int) bool { reserved += n; return true },
		commit:   func(n int) { committed += n },
		rollback: func(n int) { rolledBack += n },
		create: func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
			return overlay.TaggedBEEF{}, wantErr
		},
	}
	data := []*advertiser.AdvertisementData{
		{Protocol: overlay.ProtocolSHIP, TopicOrServiceName: "tm_example"},
		{Protocol: overlay.ProtocolSLAP, TopicOrServiceName: "ls_example"},
	}
	if _, err := limited.CreateAdvertisements(data); !errors.Is(err, wantErr) {
		t.Fatalf("mint error = %v", err)
	}
	if reserved != 2 || committed != 0 || rolledBack != 2 {
		t.Fatalf("failed mint: reserved=%d committed=%d rolled_back=%d", reserved, committed, rolledBack)
	}

	limited.create = func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
		return overlay.TaggedBEEF{Beef: []byte("minted")}, nil
	}
	if _, err := limited.CreateAdvertisements(data); err != nil {
		t.Fatal(err)
	}
	if reserved != 4 || committed != 2 || rolledBack != 2 {
		t.Fatalf("successful mint: reserved=%d committed=%d rolled_back=%d", reserved, committed, rolledBack)
	}
}

func TestSyncAdvertisementsSkipsWhileAdvertLimitIsTripped(t *testing.T) {
	state := goodneighbour.NewState(goodneighbour.Limits{AdvertMintsPerDay: 1}, nil)
	if !state.ReserveAdverts(1) || state.ReserveAdverts(1) {
		t.Fatal("fixture did not trip advert limit")
	}
	// A nil engine would panic if the sync reached the advertiser path.
	if err := syncAdvertisementsOnce(t.Context(), nil, nil, state); err != nil {
		t.Fatal(err)
	}
}
