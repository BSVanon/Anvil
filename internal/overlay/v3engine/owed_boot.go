package v3engine

import (
	"context"
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
)

// CompletionBootStats measures the keys-only scan separately from staging and
// replay. Completed counts the swept pairs settled by the boot replay.
type CompletionBootStats struct {
	Scan, Completion              time.Duration
	Scanned, Unapplied, Completed int
}

// BootCompletionStats returns the measurements from this engine's boot.
func BootCompletionStats(eng *engine.Engine) CompletionBootStats {
	if c := completionFor(eng); c != nil {
		return c.bootStats
	}
	return CompletionBootStats{}
}

// resumeOwedOnBoot runs after declared rebuilds and before the engine is served.
func (c *owedCompletion) resumeOwedOnBoot(eng *engine.Engine) {
	c.resumeOwedOnBootWithScan(eng, c.store.ScanBootOwedPairs)
}

func (c *owedCompletion) resumeOwedOnBootWithScan(eng *engine.Engine, scanOwed func(context.Context, func(storage.OwedPair, bool)) error) {
	ctx := context.Background()
	builtins := ReservedTopicNames()
	c.store.SetCompletionWaitTopics(func() []string {
		var waiting []string
		for _, topic := range builtins {
			if c.unregisteredOwedLookup(topic, eng.HasLookupService) == errBuiltinLookupUnavailable {
				waiting = append(waiting, topic)
			}
		}
		return waiting
	})
	started := time.Now()
	group := make([]storage.UnappliedPair, 0, 128)
	failedTopics := make(map[string]bool)
	var staging time.Duration
	flush := func() {
		if len(group) == 0 {
			return
		}
		start := time.Now()
		if _, err := c.store.StageUnappliedPairs(group); err != nil {
			// Retry individually to isolate preparation and write errors.
			for _, candidate := range group {
				_, err := c.store.StageUnappliedPair(candidate)
				if errors.Is(err, storage.ErrUndecodableOwed) {
					err = c.dropUndecodable(eng, candidate.OwedPair)
					if err == nil {
						_, err = c.store.StageUnappliedPair(candidate)
					}
				}
				if err != nil {
					failedTopics[candidate.Topic] = true
					c.logFailure(err)
				}
			}
		}
		staging += time.Since(start)
		clear(group)
		group = group[:0]
	}
	scanned, scanErr := c.store.ScanUnappliedPairs(func(candidate storage.UnappliedPair) {
		c.bootStats.Unapplied++
		group = append(group, candidate)
		if len(group) == cap(group) {
			flush()
		}
	})
	flush()
	c.bootStats.Scan = time.Since(started) - staging
	c.bootStats.Scanned = scanned
	c.logFailure(scanErr)
	legacyBefore, legacyReadErr := c.store.LegacyWithoutBEEFCount()
	replayScanErr := scanOwed(ctx, func(pair storage.OwedPair, swept bool) {
		err := c.CompleteOwed(ctx, eng, pair, false)
		c.logFailure(err)
		if swept && err == nil {
			c.bootStats.Completed++
		}
	})
	c.logFailure(replayScanErr)
	for _, service := range c.coord.services {
		c.logFailure(service.RetireOrphanedBootIntents(c.store.HasStoredTransaction))
	}
	c.bootStats.Completion = time.Since(started) - c.bootStats.Scan
	bookkeepingErr := c.store.RepairAbandonmentBookkeeping()
	c.logFailure(bookkeepingErr)
	c.store.LoadCompletionCounts(scanErr == nil && replayScanErr == nil && bookkeepingErr == nil, failedTopics)
	legacyAfter, err := c.store.LegacyWithoutBEEFCount()
	if count := legacyAfter - legacyBefore; legacyReadErr == nil && err == nil && count > 0 {
		c.logger.Info("overlay first-boot sweep kept legacy records without transaction data", "count", count)
	}
}
