package main

import (
	"errors"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// limitedAdvertiser reserves mint capacity before the canonical advertiser
// creates any wallet output. Embedding keeps its output finder available.
type limitedAdvertiser struct {
	*federation.Advertiser
	reserve  func(int) bool
	commit   func(int)
	rollback func(int)
	create   func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error)
	mint     *advertMintGate // refuses a create before the daily cap is touched; nil never refuses
}

func (a limitedAdvertiser) CreateAdvertisements(data []*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	if err := a.mint.Allow(); err != nil {
		return overlay.TaggedBEEF{}, err
	}
	if a.reserve != nil && !a.reserve(len(data)) {
		return overlay.TaggedBEEF{}, errors.New("advertisement mint limit reached")
	}
	create := a.create
	if create == nil {
		create = a.Advertiser.CreateAdvertisements
	}
	beef, err := create(data)
	if err != nil {
		if a.rollback != nil {
			a.rollback(len(data))
		}
		a.mint.RecordCreateFailure()
		return overlay.TaggedBEEF{}, err
	}
	if a.commit != nil {
		a.commit(len(data))
	}
	a.mint.RecordCreate(beef, data)
	return beef, nil
}
