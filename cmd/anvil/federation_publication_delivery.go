package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/advertiser"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
)

// publishAdvertisementToTracker uses the guarded Public client for the one
// tracker whose durable progress is being updated by the caller.
func publishAdvertisementToTracker(ctx context.Context, tagged overlay.TaggedBEEF, tracker string) error {
	tracker = strings.TrimRight(strings.TrimSpace(tracker), "/")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tracker+"/submit", bytes.NewReader(tagged.Beef))
	if err != nil {
		return fmt.Errorf("build advertisement tracker request: %w", err)
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	// Sorted, so the same advert always names its topics in the same order.
	topics := slices.Sorted(slices.Values(tagged.Topics))
	req.Header.Set("X-Topics", `[`+strings.Join(quotedTopics(topics), ",")+`]`)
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
		// A 2xx counts only when the tracker admitted the advert.
		return confirmAdvertAdmission(ctx, tagged, tracker, body)
	}
	answer := strings.ToLower(string(body))
	if strings.Contains(answer, "already known") || strings.Contains(answer, "already-known") || strings.Contains(answer, "txn-already-known") {
		return nil
	}
	return fmt.Errorf("public tracker rejected advertisement: status %d", resp.StatusCode)
}

func runChosenSyncAdvertisements(ctx context.Context, eng *engine.Engine, adv advertiser.Advertiser, plan publicationPlan, trackers publicationTrackers, logger *slog.Logger, intervalSecs int, gate *chosenMintGate) {
	actions := automaticAdvertActions(adv)
	if actions == nil || actions.poster == nil {
		return
	}
	if intervalSecs <= 0 {
		intervalSecs = 1800
	}
	runSync := func() error {
		return netguard.Contain(logger, "SyncChosenAdvertisements", func() error {
			return syncChosenAdvertisements(ctx, eng, adv, plan, trackers, gate)
		})
	}
	runRetry := func() error {
		defer lockAdvertisementActions(adv)()
		return netguard.Contain(logger, "RetryPublishedAdvertisements", func() error {
			retention := advertRetentionFor(adv)
			defer retention.pruneRemovals(ctx, logger)
			return actions.retryDelivery(ctx, eng, gate.mintGate(), logger)
		})
	}
	if err := runSync(); err != nil {
		logger.Error("initial selected advertisement sync failed", "error_class", netguard.ErrorClass(err))
	}
	syncTicker := time.NewTicker(time.Duration(intervalSecs) * time.Second)
	defer syncTicker.Stop()

	var retryTimer *time.Timer
	var retryC <-chan time.Time
	armRetry := func() {
		entries, err := actions.poster.Entries()
		pending := len(entries)
		if err != nil {
			logger.Error("inspect advert journal", "error_class", netguard.ErrorClass(err))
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
				logger.Error("selected advertisement sync failed", "error_class", netguard.ErrorClass(err))
			}
			armRetry()
		case <-retryC:
			if err := runRetry(); err != nil {
				logger.Error("publication delivery retry failed", "error_class", netguard.ErrorClass(err))
			}
			armRetry()
		}
	}
}
