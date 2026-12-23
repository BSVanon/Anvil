package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/goodneighbour"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/utils"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type publicOutputMarker interface {
	MakeOutputsPublic(context.Context, string, []*transaction.Outpoint) error
}

func syncAdvertisementsOnce(ctx context.Context, eng *engine.Engine, logger *slog.Logger, states ...*goodneighbour.State) error {
	if eng == nil && len(states) > 0 && states[0] != nil && states[0].AdvertLimitTripped() {
		return nil
	}
	if eng != nil {
		if federationAdvertiserURLInvalid(eng.Advertiser) {
			return nil
		}
		defer lockAdvertisementActions(eng.Advertiser)()
	}
	if eng != nil {
		defer advertRetentionFor(eng.Advertiser).pruneRemovals(ctx, logger)
	}
	publicCtx := provenance.WithIngress(ctx, provenance.IngressPublic)
	var actions *automaticAdverts
	if eng != nil {
		actions = automaticAdvertActions(eng.Advertiser)
	}
	var syncErr, replayErr error
	if actions == nil {
		syncErr = netguard.Contain(logger, "SyncAdvertisements", func() error {
			return v3engine.SyncAdvertisements(publicCtx, eng)
		})
	} else {
		replayErr = netguard.Contain(logger, "SyncAdvertisements", func() error {
			retry := actions.retryDelivery(publicCtx, eng, advertGateFor(eng.Advertiser), logger)
			return errors.Join(retry, syncJournalAdvertisements(publicCtx, eng, actions, logger))
		})
	}
	// Judge the mint whatever the sync returned, so no outcome leaves a stale
	// expectation for a later cycle.
	confirmLegacyMint(eng)
	if syncErr != nil {
		return syncErr
	}
	// A failed surplus revoke must not skip reconcile: reconcile sets the
	// doctor duplicate count and marks own outputs public.
	surplusErr := netguard.Contain(logger, "RevokeSurplusAdvertisements", func() error {
		return revokeSurplusAdvertisements(publicCtx, eng, logger)
	})
	reconcileErr := netguard.Contain(logger, "ReconcileAdvertisementProvenance", func() error {
		return reconcilePublicAdvertisements(publicCtx, eng, states...)
	})
	return errors.Join(replayErr, surplusErr, reconcileErr)
}

func automaticAdvertActions(adv advertiser.Advertiser) *automaticAdverts {
	switch a := adv.(type) {
	case *federation.Advertiser:
		actions, _ := a.Automatic.(*automaticAdverts)
		return actions
	case interface{ federationAdvertiser() *federation.Advertiser }:
		if raw := a.federationAdvertiser(); raw != nil {
			actions, _ := raw.Automatic.(*automaticAdverts)
			return actions
		}
	}
	return nil
}

func federationAdvertiserURLInvalid(adv advertiser.Advertiser) bool {
	var raw *federation.Advertiser
	switch typed := adv.(type) {
	case *federation.Advertiser:
		raw = typed
	case interface {
		federationAdvertiser() *federation.Advertiser
	}:
		raw = typed.federationAdvertiser()
	}
	return raw != nil && !utils.IsAdvertisableURI(raw.HostingURL)
}

func reconcilePublicAdvertisements(ctx context.Context, eng *engine.Engine, states ...*goodneighbour.State) error {
	if eng == nil {
		return nil
	}
	return reconcilePublicAdvertisementOutputs(ctx, eng.Storage, eng.Advertiser, states...)
}

func reconcilePublicAdvertisementOutputs(ctx context.Context, storage any, adv advertiser.Advertiser, states ...*goodneighbour.State) error {
	marker, ok := storage.(publicOutputMarker)
	if !ok || adv == nil {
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
	duplicates := uint64(0)
	for _, item := range []struct {
		protocol overlay.Protocol
		topic    string
	}{
		{protocol: overlay.ProtocolSHIP, topic: "tm_ship"},
		{protocol: overlay.ProtocolSLAP, topic: "tm_slap"},
	} {
		outputs, extra, err := currentAdvertisementOutputs(adv, item.protocol, item.topic)
		if err != nil {
			return err
		}
		duplicates += extra
		all = append(all, resolved{protocol: item.protocol, topic: item.topic, outputs: outputs})
	}
	if len(states) > 0 && states[0] != nil {
		states[0].SetDuplicateAdverts(duplicates)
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
func currentAdvertisementOutputs(adv advertiser.Advertiser, protocol overlay.Protocol, topic string) ([]*transaction.Outpoint, uint64, error) {
	finder, ok := adv.(federation.AdvertisementOutputFinder)
	if !ok {
		return nil, 0, nil
	}
	direct, err := finder.FindAllAdvertisementOutputs(protocol)
	if err != nil {
		return nil, 0, fmt.Errorf("find %s advertisement outputs: %w", protocol, err)
	}
	seen := make(map[transaction.Outpoint]struct{}, len(direct))
	groups := make(map[advertisementGroup]uint64, len(direct))
	out := make([]*transaction.Outpoint, 0, len(direct))
	duplicates := uint64(0)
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
		if output.LockingScript == nil {
			continue
		}
		decoded, err := adv.ParseAdvertisement(output.LockingScript)
		if err != nil {
			return nil, 0, fmt.Errorf("decode %s advertisement output: %w", protocol, err)
		}
		if decoded == nil || decoded.Protocol != protocol {
			return nil, 0, fmt.Errorf("decode %s advertisement output: protocol mismatch", protocol)
		}
		key := advertisementGroup{Protocol: decoded.Protocol, TopicOrService: decoded.TopicOrService, URL: decoded.Domain}
		if groups[key] > 0 {
			duplicates++
		}
		groups[key]++
	}
	return out, duplicates, nil
}

type advertisementGroup struct {
	Protocol       overlay.Protocol
	TopicOrService string
	URL            string
}
