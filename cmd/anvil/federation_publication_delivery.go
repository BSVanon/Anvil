package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

func submitPublishedAdvertisement(ctx context.Context, eng *engine.Engine, ledger *publication.Ledger, tagged overlay.TaggedBEEF, protocol overlay.Protocol, trackers []string, mint *advertMintGate, isMint bool, retention ...*advertRetention) error {
	txID, err := ledger.Add(tagged, protocol, trackers)
	if err != nil {
		if isMint {
			// The mint was created and cannot be recorded for delivery.
			mint.RecordSubmitFailure("")
		}
		return fmt.Errorf("record advertisement delivery: %w", err)
	}
	var policy *advertRetention
	if len(retention) != 0 {
		policy = retention[0]
	}
	return deliverPendingPublications(ctx, eng, ledger, mint, policy.reviewPublication(txID))
}

// retryPublicationDeliveries submits and delivers the ledger's pending
// entries. A failed local submit of the gate's last mint counts as a mint
// failure (once; the entry stays pending and is retried).
func retryPublicationDeliveries(ctx context.Context, eng *engine.Engine, ledger *publication.Ledger, mint *advertMintGate, retention ...*advertRetention) error {
	var policy *advertRetention
	if len(retention) != 0 {
		policy = retention[0]
	}
	return deliverPendingPublications(ctx, eng, ledger, mint, policy.reviewPublication(""))
}

func deliverPendingPublications(ctx context.Context, eng *engine.Engine, ledger *publication.Ledger, mint *advertMintGate, review func(publication.Entry) publication.RetryDecision) error {
	return ledger.Retry(ctx, func(ctx context.Context, entry publication.Entry) error {
		tagged, err := taggedPublication(entry)
		if err != nil {
			return err
		}
		_, err = v3engine.Submit(ctx, eng, tagged, engine.SubmitModeCurrent, nil)
		if err != nil {
			mint.RecordSubmitFailure(entry.TxID)
		}
		return err
	}, func(ctx context.Context, entry publication.Entry, tracker string) error {
		tagged, err := taggedPublication(entry)
		if err != nil {
			return err
		}
		if err := publishAdvertisementToTracker(ctx, tagged, tracker); err != nil {
			return err
		}
		if len(entry.RemainingTrackers) == 1 {
			mint.RecordSubmitSuccess(entry.TxID)
		}
		return nil
	}, review)
}

func taggedPublication(entry publication.Entry) (overlay.TaggedBEEF, error) {
	topic := ""
	switch overlay.Protocol(entry.Protocol) {
	case overlay.ProtocolSHIP:
		topic = "tm_ship"
	case overlay.ProtocolSLAP:
		topic = "tm_slap"
	default:
		return overlay.TaggedBEEF{}, fmt.Errorf("unsupported publication protocol %q", entry.Protocol)
	}
	return overlay.TaggedBEEF{Beef: entry.Beef, Topics: []string{topic}}, nil
}

// publishAdvertisementToTracker uses the guarded Public client for the one
// tracker whose durable progress is being updated by the caller.
func publishAdvertisementToTracker(ctx context.Context, tagged overlay.TaggedBEEF, tracker string) error {
	tracker = strings.TrimRight(strings.TrimSpace(tracker), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tracker+"/submit", bytes.NewReader(tagged.Beef))
	if err != nil {
		return fmt.Errorf("build advertisement tracker request: %w", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Topics", `[`+strings.Join(quotedTopics(tagged.Topics), ",")+`]`)
	resp, err := netguard.PublicDo(netguard.PublicClient(netguard.Options{}), req)
	if err != nil {
		return fmt.Errorf("send advertisement to public tracker: %w", err)
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	closeErr := resp.Body.Close()
	if readErr != nil {
		return fmt.Errorf("read public tracker response: %w", readErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close public tracker response: %w", closeErr)
	}
	if resp.StatusCode >= http.StatusOK && resp.StatusCode < http.StatusMultipleChoices {
		return nil
	}
	answer := strings.ToLower(string(body))
	if strings.Contains(answer, "already known") || strings.Contains(answer, "already-known") || strings.Contains(answer, "txn-already-known") {
		return nil
	}
	return fmt.Errorf("public tracker rejected advertisement: status %d", resp.StatusCode)
}

func runChosenSyncAdvertisements(ctx context.Context, eng *engine.Engine, adv advertiser.Advertiser, plan publicationPlan, trackers publicationTrackers, ledger *publication.Ledger, logger *slog.Logger, intervalSecs int, gate *chosenMintGate) {
	if intervalSecs <= 0 {
		intervalSecs = 1800
	}
	runSync := func() error {
		return netguard.Contain(logger, "SyncChosenAdvertisements", func() error {
			return syncChosenAdvertisements(ctx, eng, adv, plan, trackers, ledger, gate)
		})
	}
	runRetry := func() error {
		return netguard.Contain(logger, "RetryPublishedAdvertisements", func() error {
			retention := advertRetentionFor(adv)
			defer retention.pruneRemovals(ctx, logger)
			return retryPublicationDeliveries(ctx, eng, ledger, gate.mintGate(), retention)
		})
	}
	if err := runSync(); err != nil {
		logger.Error("initial selected advertisement sync failed", "error", err)
	}
	syncTicker := time.NewTicker(time.Duration(intervalSecs) * time.Second)
	defer syncTicker.Stop()

	var retryTimer *time.Timer
	var retryC <-chan time.Time
	armRetry := func() {
		pending, err := ledger.PendingCount()
		if err != nil {
			logger.Error("inspect publication delivery ledger", "error", err)
			pending = 0
		}
		if pending == 0 {
			if retryTimer != nil {
				retryTimer.Stop()
			}
			retryC = nil
			return
		}
		if retryTimer == nil {
			retryTimer = time.NewTimer(publication.RetryInterval)
		} else {
			retryTimer.Stop()
			retryTimer.Reset(publication.RetryInterval)
		}
		retryC = retryTimer.C
	}
	defer func() {
		if retryTimer != nil {
			retryTimer.Stop()
		}
	}()
	armRetry()
	for {
		select {
		case <-ctx.Done():
			return
		case <-syncTicker.C:
			if err := runSync(); err != nil {
				logger.Error("selected advertisement sync failed", "error", err)
			}
			armRetry()
		case <-retryC:
			if err := runRetry(); err != nil {
				logger.Error("publication delivery retry failed", "error", err)
			}
			armRetry()
		}
	}
}
