package main

import (
	"context"
	"log/slog"
	"slices"

	"github.com/BSVanon/Anvil/internal/overlay/declared/operations"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

func (r *advertRetention) pruneRemovals(ctx context.Context, logger *slog.Logger) {
	if r == nil || federationAdvertiserURLInvalid(r.advertiser) {
		return
	}
	covered, err := coveredAdverts(automaticAdvertActions(r.advertiser))
	if err != nil {
		logger.Warn("declared advertisement removal cleanup unavailable", "code", operations.AdvertRetentionUnavailable)
		return
	}
	pruned, err := operations.PruneAdvertRemovals(r.dir, func(applied []operations.AdvertNames) ([]operations.AdvertNames, error) {
		managers, services := make(map[string]bool), make(map[string]bool)
		for _, pair := range applied {
			managers[pair.Manager] = false
			if pair.Service != "" {
				services[pair.Service] = false
			}
		}
		adv := r.advertiser
		identity, err := adv.IdentityKeyHex(ctx)
		if err != nil {
			return nil, err
		}
		err = federation.VisitLocalAdvertNames(adv.SHIPStore, adv.SLAPStore, adv.HostingURL, identity, func(protocol overlay.Protocol, name string) bool {
			if protocol == overlay.ProtocolSLAP {
				if _, tracked := services[name]; tracked {
					services[name] = true
				}
			} else if _, tracked := managers[name]; tracked {
				managers[name] = true
			}
			return true
		})
		if err != nil {
			return nil, err
		}
		return slices.DeleteFunc(applied, func(pair operations.AdvertNames) bool {
			return managers[pair.Manager] || services[pair.Service] || covered[pair.Manager] || covered[pair.Service]
		}), nil
	})
	for _, pair := range pruned {
		if !r.hosted(overlay.ProtocolSHIP, pair.Manager) {
			pair.Manager = ""
		}
		if !r.hosted(overlay.ProtocolSLAP, pair.Service) {
			pair.Service = ""
		}
		if (pair.Manager != "" || pair.Service != "") && !slices.Contains(r.completed, pair) {
			r.completed = append(r.completed, pair)
		}
	}
	if err != nil {
		logger.Warn("declared advertisement removal cleanup unavailable", "code", operations.AdvertRetentionUnavailable)
	}
}
