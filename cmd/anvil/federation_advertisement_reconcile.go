package main

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type publicOutputMarker interface {
	MakeOutputsPublic(context.Context, string, []*transaction.Outpoint) error
}

func syncAdvertisementsOnce(ctx context.Context, eng *engine.Engine, logger *slog.Logger) error {
	publicCtx := provenance.WithIngress(ctx, provenance.IngressPublic)
	if err := netguard.Contain(logger, "SyncAdvertisements", func() error {
		return v3engine.SyncAdvertisements(publicCtx, eng)
	}); err != nil {
		return err
	}
	return netguard.Contain(logger, "ReconcileAdvertisementProvenance", func() error {
		return reconcilePublicAdvertisements(publicCtx, eng)
	})
}

func reconcilePublicAdvertisements(ctx context.Context, eng *engine.Engine) error {
	marker, ok := eng.Storage.(publicOutputMarker)
	if !ok || eng.Advertiser == nil {
		return nil
	}
	type resolved struct {
		protocol overlay.Protocol
		topic    string
		outputs  []*transaction.Outpoint
	}
	// Resolve both protocols before publishing either, so a lookup or wallet
	// error makes no output public.
	all := make([]resolved, 0, 2)
	for _, item := range []struct {
		protocol overlay.Protocol
		topic    string
	}{
		{protocol: overlay.ProtocolSHIP, topic: "tm_ship"},
		{protocol: overlay.ProtocolSLAP, topic: "tm_slap"},
	} {
		outputs, err := currentAdvertisementOutputs(eng.Advertiser, item.protocol, item.topic)
		if err != nil {
			return err
		}
		all = append(all, resolved{protocol: item.protocol, topic: item.topic, outputs: outputs})
	}
	for _, item := range all {
		if err := marker.MakeOutputsPublic(ctx, item.topic, item.outputs); err != nil {
			return fmt.Errorf("make %s advertisements public: %w", item.protocol, err)
		}
	}
	return nil
}

// currentAdvertisementOutputs returns this node's own advertisement outputs in
// the storage topic. Only an advertiser that names its outputs by this node's
// identity is used; the canonical FindAllAdvertisements matches by domain
// alone, which another identity can claim, so any other advertiser makes no
// output public.
func currentAdvertisementOutputs(adv advertiser.Advertiser, protocol overlay.Protocol, topic string) ([]*transaction.Outpoint, error) {
	finder, ok := adv.(federation.AdvertisementOutputFinder)
	if !ok {
		return nil, nil
	}
	direct, err := finder.FindAllAdvertisementOutputs(protocol)
	if err != nil {
		return nil, fmt.Errorf("find %s advertisement outputs: %w", protocol, err)
	}
	seen := make(map[transaction.Outpoint]struct{}, len(direct))
	out := make([]*transaction.Outpoint, 0, len(direct))
	for _, output := range direct {
		if output.Topic != topic {
			continue
		}
		if _, duplicate := seen[output.Outpoint]; duplicate {
			continue
		}
		seen[output.Outpoint] = struct{}{}
		outpoint := output.Outpoint
		out = append(out, &outpoint)
	}
	return out, nil
}
