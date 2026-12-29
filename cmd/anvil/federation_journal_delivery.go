package main

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func (t publicationTrackers) forTopics(topics []string) []nodepost.Tracker {
	var trackers []nodepost.Tracker
	for _, topic := range topics {
		endpoints := t.ship
		if topic == "tm_slap" {
			endpoints = t.slap
		}
		for _, endpoint := range endpoints {
			url := strings.TrimRight(strings.TrimSpace(endpoint), "/")
			if url == "" {
				continue
			}
			i := slices.IndexFunc(trackers, func(t nodepost.Tracker) bool { return t.URL == url })
			if i < 0 {
				trackers = append(trackers, nodepost.Tracker{URL: url, Topics: []string{topic}})
			} else if !slices.Contains(trackers[i].Topics, topic) {
				trackers[i].Topics = append(trackers[i].Topics, topic)
			}
		}
	}
	return trackers
}

func (a *automaticAdverts) retryDelivery(ctx context.Context, eng *engine.Engine, mint *advertMintGate, logger *slog.Logger) error {
	recovery := a.recoverIntents(ctx)
	retention := a.retention
	if retention == nil {
		retention = advertRetentionFor(eng.Advertiser)
	}
	removed := a.withdrawRemovedMints(ctx, eng, retention)
	// A journaled mint publishes whole whether or not its withdrawal is signed.
	delivery := advertJournalDelivery(eng, a.checkDelivery, mint, logger)
	return errors.Join(recovery, removed, a.poster.RetryDelivery(ctx, a.now(), publication.Expiry, delivery))
}

func advertJournalDelivery(eng *engine.Engine, verify func(context.Context, nodepost.Candidate) error, mint *advertMintGate, logger *slog.Logger) nodepost.Delivery {
	check := func(ctx context.Context, e nodepost.Entry, c nodepost.Candidate) error {
		if e.Kind == nodepost.Mint || e.Kind == nodepost.AutomaticWithdrawal {
			return verify(ctx, c)
		}
		return nil
	}
	return nodepost.Delivery{
		Admit: func(ctx context.Context, e nodepost.Entry, c nodepost.Candidate) error {
			if err := check(ctx, e, c); err != nil {
				return err
			}
			topics := entryAdmissionTopics(e)
			ctx = provenance.WithIngress(ctx, provenance.IngressPublic)
			tagged := overlay.TaggedBEEF{Beef: c.Signed, Topics: topics}
			_, err := v3engine.Submit(ctx, eng, tagged, engine.SubmitModeHistorical, nil)
			if e.Kind == nodepost.Mint {
				if err != nil {
					mint.RecordSubmitFailure(c.TxID)
				} else if len(e.Trackers) == 0 {
					mint.RecordSubmitSuccess(c.TxID)
				}
			}
			return err
		},
		Send: func(ctx context.Context, e nodepost.Entry, c nodepost.Candidate, tracker nodepost.Tracker) error {
			tagged := overlay.TaggedBEEF{Beef: c.Signed, Topics: tracker.Topics}
			if err := publishAdvertisementToTracker(ctx, tagged, tracker.URL); err != nil {
				return err
			}
			if e.Kind == nodepost.Mint && !slices.ContainsFunc(e.Trackers, func(other nodepost.Tracker) bool {
				return other.URL != tracker.URL && !other.Delivered
			}) {
				mint.RecordSubmitSuccess(c.TxID)
			}
			return nil
		},
		Retire: func(ctx context.Context, _ nodepost.Entry, c nodepost.Candidate) error {
			return removeLosingAdvertOutputs(ctx, eng, c)
		},
		Expired: func(e nodepost.Entry, tracker nodepost.Tracker) {
			id := e.Outcome
			if id == "" {
				id = e.Original.TxID
			}
			logger.Warn("publication delivery expired after seven days", "txid", id, "topics", tracker.Topics)
		},
	}
}

func entryAdmissionTopics(e nodepost.Entry) []string {
	if e.Legacy == nil {
		return e.Intent.Topics
	}
	var topics []string
	for _, topic := range e.Legacy.Topics {
		if !slices.Contains(e.Legacy.LocalTopics, topic) {
			topics = append(topics, topic)
		}
	}
	return topics
}

func removeLosingAdvertOutputs(ctx context.Context, eng *engine.Engine, c nodepost.Candidate) error {
	tx, err := transaction.NewTransactionFromBEEF(c.Signed)
	if err != nil {
		return err
	}
	for index, output := range tx.Outputs {
		ad, err := federation.ParseAdvertisement(output.LockingScript)
		if err != nil {
			continue
		}
		topic, lookup := "tm_ship", "ls_ship"
		if ad.Protocol == overlay.ProtocolSLAP {
			topic, lookup = "tm_slap", "ls_slap"
		}
		outpoint := &transaction.Outpoint{Txid: *tx.TxID(), Index: uint32(index)}
		if err := eng.Storage.DeleteOutput(ctx, outpoint, topic); err != nil {
			return err
		}
		if service, ok := eng.GetLookupService(lookup); ok {
			if err := service.OutputEvicted(ctx, outpoint); err != nil {
				return err
			}
		}
	}
	return nil
}

func retryAdvertDelivery(ctx context.Context, eng *engine.Engine, logger *slog.Logger) {
	defer lockAdvertisementActions(eng.Advertiser)()
	if err := automaticAdvertActions(eng.Advertiser).retryDelivery(ctx, eng, advertGateFor(eng.Advertiser), logger); err != nil {
		logger.Warn("publication delivery retry failed", "error_class", netguard.ErrorClass(err))
	}
}
