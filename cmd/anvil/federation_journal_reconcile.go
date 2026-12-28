package main

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

func coveredAdverts(actions *automaticAdverts) (map[string]bool, error) {
	if actions == nil {
		return nil, nil
	}
	entries, err := actions.poster.Entries()
	if err != nil {
		return nil, err
	}
	covered := make(map[string]bool)
	for _, entry := range entries {
		for _, name := range entry.AdvertNames() {
			covered[name] = true
		}
	}
	return covered, nil
}

// The canonical reconciliation batches both protocols for an open publisher.
// Keep that selection and let the journal own submission of the batch.
func syncJournalAdvertisements(ctx context.Context, eng *engine.Engine, actions *automaticAdverts, logger *slog.Logger) error {
	covered, err := coveredAdverts(actions)
	if err != nil {
		return err
	}
	retention := advertRetentionFor(eng.Advertiser)
	policy := sync.OnceValue(retention.snapshot)
	plan := publicationPlan{
		ship: slices.Sorted(maps.Keys(eng.ListTopicManagers())),
		slap: slices.Sorted(maps.Keys(eng.ListLookupServiceProviders())),
	}
	var mint []*advertiser.AdvertisementData
	var withdraw []*advertiser.Advertisement
	for _, protocol := range []overlay.Protocol{overlay.ProtocolSHIP, overlay.ProtocolSLAP} {
		existing, err := eng.Advertiser.FindAllAdvertisements(protocol)
		if err != nil {
			return err
		}
		present := make(map[string]bool)
		for _, ad := range existing {
			name := ad.TopicOrService
			present[name] = present[name] || ad.Domain == eng.HostingURL
			if !covered[name] && !plan.wants(protocol, name) {
				withdraw = append(withdraw, ad)
			}
		}
		wanted := plan.ship
		if protocol == overlay.ProtocolSLAP {
			wanted = plan.slap
		}
		for _, name := range wanted {
			if mintAdvertisableName(eng.Advertiser, protocol, name) && !covered[name] && !present[name] && !policy().removed(protocol, name) {
				mint = append(mint, &advertiser.AdvertisementData{Protocol: protocol, TopicOrServiceName: name})
			}
		}
	}
	var mintErr, withdrawErr error
	if len(mint) != 0 {
		_, mintErr = eng.Advertiser.CreateAdvertisements(mint)
		if errors.Is(mintErr, errAdvertNotAdvertisable) {
			mintErr = nil
		}
	}
	if len(withdraw) != 0 {
		_, withdrawErr = eng.Advertiser.RevokeAdvertisements(withdraw)
		if errors.Is(withdrawErr, federation.ErrNoSpendableAdvertisements) || errors.Is(withdrawErr, nodepost.ErrPending) {
			withdrawErr = nil
		}
	}
	return errors.Join(mintErr, withdrawErr, actions.retryDelivery(ctx, eng, advertGateFor(eng.Advertiser), logger))
}

func advertGateFor(adv advertiser.Advertiser) *advertMintGate {
	if limited, ok := adv.(limitedAdvertiser); ok {
		return limited.mint
	}
	return nil
}
