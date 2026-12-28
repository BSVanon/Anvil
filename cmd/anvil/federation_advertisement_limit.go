package main

import (
	"errors"
	"log/slog"
	"sync"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/BSVanon/Anvil/internal/wallet"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/utils"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

var errAdvertRemoved = errors.New("advertisement topic removed")
var errAdvertNotAdvertisable = errors.New("no names eligible for SHIP/SLAP advertisement")

// limitedAdvertiser reserves mint capacity before the canonical advertiser
// creates any wallet output. Embedding keeps its output finder available.
type limitedAdvertiser struct {
	*federation.Advertiser
	tripped     func() bool
	reserve     func(int) bool
	commit      func(int)
	rollback    func(int)
	create      func([]*advertiser.AdvertisementData) (overlay.TaggedBEEF, error)
	retention   *advertRetention
	mint        *advertMintGate // refuses a create before the daily cap is touched
	warnedNames *sync.Map
}

func (a limitedAdvertiser) federationAdvertiser() *federation.Advertiser { return a.Advertiser }

func mintAdvertisableName(adv advertiser.Advertiser, protocol overlay.Protocol, name string) bool {
	if publication.AdvertisableName(protocol, name) {
		return true
	}
	if limited, ok := adv.(limitedAdvertiser); ok && limited.warnedNames != nil {
		if _, warned := limited.warnedNames.LoadOrStore(name, struct{}{}); !warned {
			slog.Warn("name is outside the canonical SHIP/SLAP discovery grammar", "name", name)
		}
	}
	return false
}

func (a limitedAdvertiser) CreateAdvertisements(data []*advertiser.AdvertisementData) (overlay.TaggedBEEF, error) {
	// Refuse before the mint gate and daily reservation: this configuration
	// error is not a failed mint and canonical admittance cannot store it.
	if a.Advertiser != nil && !utils.IsAdvertisableURI(a.HostingURL) {
		return overlay.TaggedBEEF{}, federation.ErrHostingURLNotAdvertisable
	}
	eligible := make([]*advertiser.AdvertisementData, 0, len(data))
	for _, item := range data {
		if item != nil && mintAdvertisableName(a, item.Protocol, item.TopicOrServiceName) {
			eligible = append(eligible, item)
		}
	}
	if len(eligible) == 0 {
		return overlay.TaggedBEEF{}, errAdvertNotAdvertisable
	}
	data = eligible
	if a.tripped != nil && a.tripped() {
		return overlay.TaggedBEEF{}, errMintGated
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
		if errors.Is(err, wallet.ErrAdvertFunding) {
			a.mint.noteFunding(true, errors.Is(err, wallet.ErrAdvertFundingUnconfirmed))
		} else if !errors.Is(err, nodepost.ErrPending) && !errors.Is(err, nodepost.ErrDurability) {
			a.mint.RecordCreateFailure()
		}
		return overlay.TaggedBEEF{}, err
	}
	if a.commit != nil {
		a.commit(len(data))
	}
	a.mint.noteFunding(false)
	a.mint.RecordCreate(beef, data)
	return beef, nil
}
