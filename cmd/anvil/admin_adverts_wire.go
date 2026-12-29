package main

import (
	"context"
	"time"

	"github.com/BSVanon/Anvil/internal/api"
	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/nodepost"
	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func (rt *nodeRuntime) wireAdminAdvertisements(w wallet.Interface, state func(context.Context, []byte, *chainhash.Hash) api.AdvertActionState, signed func(context.Context, []byte) ([]byte, *chainhash.Hash)) {
	if w == nil || rt.v3Eng == nil || rt.nodePoster == nil {
		return
	}
	trackers := publicationDeliveryTrackers(rt.cfg)
	ops := &api.AdminAdvertisements{
		Advertiser:   federation.NewAdvertiser(w, rt.cfg.Node.PublicURL, rt.shipStore, rt.slapStore, rt.anvilStore),
		DataDir:      rt.cfg.Node.DataDir,
		Submit:       advertRevocationSubmitter(rt.v3Eng),
		Deliver:      publishAdvertisementToTracker,
		Posting:      rt.nodePoster,
		Poster:       rt.nodePoster,
		ActionState:  state,
		SignedAction: signed,
		Trackers:     map[string][]string{"tm_ship": trackers.ship, "tm_slap": trackers.slap},
	}
	ops.RetryDelivery = func(ctx context.Context, key string) error {
		delivery := advertJournalDelivery(rt.v3Eng, nil, rt.advertMintGate, rt.logger)
		delivery.Accept = func(entry nodepost.Entry) bool {
			if key != "" {
				return entry.Kind == nodepost.ManualWithdrawal && entry.Key == key
			}
			return entry.Kind == nodepost.ManualWithdrawal || entry.Kind == nodepost.LegacyDelivery
		}
		delivery.Admit = func(ctx context.Context, entry nodepost.Entry, candidate nodepost.Candidate) error {
			return ops.Submit(ctx, overlay.TaggedBEEF{Beef: candidate.Signed, Topics: entryAdmissionTopics(entry)})
		}
		delivery.Send = func(ctx context.Context, _ nodepost.Entry, candidate nodepost.Candidate, tracker nodepost.Tracker) error {
			return ops.Deliver(ctx, overlay.TaggedBEEF{Beef: candidate.Signed, Topics: tracker.Topics}, tracker.URL)
		}
		return rt.nodePoster.RetryDelivery(ctx, time.Now(), publication.Expiry, delivery)
	}
	rt.advertOps = ops
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	rt.addCleanup(func() {
		cancel()
		<-done
	})
	recoverRevocation := func() {
		attempt, stop := context.WithTimeout(ctx, 2*time.Minute)
		defer stop()
		if err := ops.RecoverRevocation(attempt); err != nil && ctx.Err() == nil {
			rt.logger.Warn("advertisement revocation recovery pending", "error_class", netguard.ErrorClass(err))
		}
		if err := ops.RetryDelivery(attempt, ""); err != nil && ctx.Err() == nil {
			rt.logger.Warn("advertisement delivery pending", "error_class", netguard.ErrorClass(err))
		}
	}
	recoverRevocation()
	go func() {
		defer close(done)
		ticker := time.NewTicker(publication.RetryInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				recoverRevocation()
			}
		}
	}()
}

func advertRevocationSubmitter(eng *engine.Engine) func(context.Context, overlay.TaggedBEEF) error {
	return func(ctx context.Context, tagged overlay.TaggedBEEF) error {
		ctx = provenance.WithIngress(ctx, provenance.IngressPublic)
		// The engine's historical mode verifies and admits the transaction
		// without broadcasting it or propagating it to the tracker network.
		_, err := v3engine.Submit(ctx, eng, tagged, engine.SubmitModeHistorical, nil)
		return err
	}
}

func lockAdvertisementActions(adv advertiser.Advertiser) func() {
	if publisher, ok := adv.(interface{ LockAdvertisementActions() func() }); ok {
		return publisher.LockAdvertisementActions()
	}
	return func() {}
}
