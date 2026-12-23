package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// revokeSurplusAdvertisements runs after the engine's own reconciliation. The
// engine counts a duplicate advert as already advertised, so it never revokes
// one. This revokes every own advert of a hosted topic or service except the
// newest, in one transaction for both protocols.
func revokeSurplusAdvertisements(ctx context.Context, eng *engine.Engine, logger *slog.Logger) error {
	if eng == nil {
		return nil
	}
	finder, ok := eng.Advertiser.(federation.SurplusFinder)
	if !ok {
		return nil
	}
	actions := automaticAdvertActions(eng.Advertiser)
	covered, err := coveredAdverts(actions)
	if err != nil {
		return err
	}
	managers, services := eng.ListTopicManagers(), eng.ListLookupServiceProviders()
	var surplus []*advertiser.Advertisement
	for _, protocol := range []overlay.Protocol{overlay.ProtocolSHIP, overlay.ProtocolSLAP} {
		hosted := func(name string) bool { _, ok := managers[name]; return ok }
		if protocol == overlay.ProtocolSLAP {
			hosted = func(name string) bool { _, ok := services[name]; return ok }
		}
		found, err := finder.SurplusAdvertisements(protocol, hosted)
		if err != nil {
			return fmt.Errorf("find surplus %s advertisements: %w", protocol, err)
		}
		for _, ad := range found {
			if !covered[ad.TopicOrService] {
				surplus = append(surplus, ad)
			}
		}
		// The engine still hosts declarations loaded at boot. Include
		// explicit removals of those adverts until the next restart.
		if retention := advertRetentionFor(eng.Advertiser); retention != nil {
			s := retention.snapshot()
			if len(s.removals) == 0 {
				continue
			}
			current, err := eng.Advertiser.FindAllAdvertisements(protocol)
			if err != nil {
				return err
			}
			for _, ad := range current {
				if !covered[ad.TopicOrService] && hosted(ad.TopicOrService) && s.removed(protocol, ad.TopicOrService) {
					surplus = append(surplus, ad)
				}
			}
		}
	}
	if len(surplus) == 0 {
		return nil
	}
	tagged, err := eng.Advertiser.RevokeAdvertisements(surplus)
	if errors.Is(err, federation.ErrNoSpendableAdvertisements) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("revoke surplus advertisements: %w", err)
	}
	if logger != nil {
		logger.Info("revoking surplus duplicate advertisements", "count", len(surplus))
	}
	if actions != nil {
		return actions.retryDelivery(ctx, eng, advertGateFor(eng.Advertiser), logger)
	}
	if _, err := v3engine.Submit(ctx, eng, tagged, engine.SubmitModeCurrent, nil); err != nil {
		return fmt.Errorf("submit surplus advertisement revocation: %w", err)
	}
	return nil
}
