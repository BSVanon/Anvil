package main

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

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
	data := []*advertiser.AdvertisementData{{}, {}}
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
