package main

import (
	"errors"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/utils"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

var errAdvertRemoved = errors.New("advertisement topic removed")

// limitedAdvertiser reserves mint capacity before the canonical advertiser
// creates any wallet output. Embedding keeps its output finder available.
type limitedAdvertiser struct {
	*federation.Advertiser
	reserve   func(int) bool
	commit    func(int)
	rollback  func(int)
	create    func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error)
	retention *advertRetention
	mint      *advertMintGate // refuses a create before the daily cap is touched; nil never refuses
}

func (a limitedAdvertiser) federationAdvertiser() *federation.Advertiser { return a.Advertiser }

func (a limitedAdvertiser) CreateAdvertisements(data []*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	// Refuse before the mint gate and daily reservation: this configuration
	// error is not a failed mint and canonical admittance cannot store it.
	if a.Advertiser != nil && !utils.IsAdvertisableURI(a.HostingURL) {
		return overlay.TaggedBEEF{}, federation.ErrHostingURLNotAdvertisable
	}
	if a.retention != nil {
		s := a.retention.snapshot()
		eligible := make([]*advertiser.AdvertisementData, 0, len(data))
		for _, item := range data {
			if !s.removed(item.Protocol, item.TopicOrServiceName) {
				eligible = append(eligible, item)
			}
		}
		if len(eligible) == 0 {
			return overlay.TaggedBEEF{}, errAdvertRemoved
		}
		data = eligible
	}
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
