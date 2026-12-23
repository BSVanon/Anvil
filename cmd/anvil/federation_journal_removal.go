package main

import (
	"context"
	"errors"
	"slices"

	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func removedMint(e nodepost.Entry, policy advertRetentionSnapshot) bool {
	return e.AdvertMint() &&
		(e.Kind == nodepost.LegacyDelivery || e.Stage != nodepost.StageSettled || e.Outcome == e.Original.TxID || e.Replacement != nil && e.Outcome == e.Replacement.TxID) &&
		slices.ContainsFunc(e.AdvertNames(), func(name string) bool {
			return policy.removed(overlay.ProtocolSHIP, name) || policy.removed(overlay.ProtocolSLAP, name)
		})
}

func (a *automaticAdverts) withdrawRemovedMints(ctx context.Context, eng *engine.Engine, retention *advertRetention) error {
	if retention == nil {
		return nil
	}
	policy := retention.snapshot()
	if len(policy.removals) == 0 {
		return nil
	}
	entries, err := a.poster.Entries()
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		if entry.Stage != nodepost.StageSettled || !removedMint(entry, policy) {
			continue
		}
		if err := a.withdrawRemovedMint(ctx, eng, retention.advertiser, entry, policy); err != nil && !errors.Is(err, nodepost.ErrPending) {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (a *automaticAdverts) withdrawRemovedMint(ctx context.Context, eng *engine.Engine, publisher *federation.Advertiser, entry nodepost.Entry, policy advertRetentionSnapshot) error {
	if entry.Replacement != nil && entry.Outcome == entry.Replacement.TxID {
		if err := removeLosingAdvertOutputs(ctx, eng, entry.Original); err != nil {
			return err
		}
	}
	if a.proofs.proofs == nil {
		return nodepost.ErrPending
	}
	beef, _, err := a.proofs.proofs.FetchBEEFQuiet(ctx, entry.Outcome)
	if err != nil {
		return err
	}
	tx, err := transaction.NewTransactionFromBEEF(beef)
	if err != nil || tx.TxID().String() != entry.Outcome {
		return nodepost.ErrPending
	}
	var ads []*advertiser.Advertisement
	var inputs, names, topics []string
	for i, out := range tx.Outputs {
		ad, err := federation.ParseAdvertisement(out.LockingScript)
		if err != nil || !slices.Contains(entry.AdvertNames(), ad.TopicOrService) || !policy.removed(ad.Protocol, ad.TopicOrService) {
			continue
		}
		if !slices.Contains(names, ad.TopicOrService) {
			names = append(names, ad.TopicOrService)
		}
		topic := "tm_ship"
		if ad.Protocol == overlay.ProtocolSLAP {
			topic = "tm_slap"
		}
		if !slices.Contains(topics, topic) {
			topics = append(topics, topic)
		}
		outpoint := (transaction.Outpoint{Txid: *tx.TxID(), Index: uint32(i)}).String()
		if entry.Kind == nodepost.LegacyDelivery && len(a.proofs.verify(ctx, outpoint, "")) == 0 {
			return nodepost.ErrPending
		}
		ads = append(ads, &advertiser.Advertisement{Protocol: ad.Protocol, TopicOrService: ad.TopicOrService, Beef: beef, OutputIndex: uint32(i)})
		inputs = append(inputs, outpoint)
	}
	if len(inputs) == 0 {
		return nodepost.ErrInput
	}
	_, err = a.build(ctx, nodepost.AutomaticWithdrawal, names, topics, inputs, entry.Key,
		func(keep func([]byte, string) error, _ map[string]bool) (nodepost.Candidate, error) {
			tagged, err := publisher.BuildAutomaticRevocation(ctx, ads, func(ref []byte) error { return keep(ref, "") })
			return nodepost.Candidate{Signed: tagged.Beef}, err
		})
	return err
}
