package api

import (
	"errors"
	"fmt"
	"time"

	"github.com/BSVanon/Anvil/internal/errclass"
)

func (pg *PaymentGate) openPaymentReplayStore(dataDir string) {
	pg.replayStateMu.Lock()
	pg.replayState = paymentReplayAvailable
	pg.directClaimsDone = make(chan struct{})
	close(pg.directClaimsDone)
	pg.replayDataDir = dataDir
	pg.replayMemoryOnly = dataDir == ""
	pg.replayStateMu.Unlock()
	if dataDir == "" {
		return
	}

	pg.setPaymentReplayState(paymentReplayUnavailable)
	pg.replayStop = make(chan struct{})
	pg.replayDone = make(chan struct{})
	now := pg.replays.now()
	store, result, err := openDirectPaymentReplayStoreWithOps(dataDir, now, pg.replayFileOps)
	if store != nil && !pg.installPaymentReplayStore(store) {
		_ = store.close()
		store = nil
	}
	if err == nil && store != nil {
		pg.applyPaymentReplayLoad(result)
		err = pg.rewritePaymentReplays(true)
	}
	if err != nil {
		pg.logReplayOperationFailure("direct-payment replay protection unavailable at boot", now, err)
	} else {
		pg.setPaymentReplayState(paymentReplayAvailable)
		pg.replayLastCleanup = now
	}
	if pg.replayTicks != nil {
		go pg.runPaymentReplayMaintenance(pg.replayTicks)
	} else {
		go func() {
			ticker := time.NewTicker(directPaymentReplayRetryEvery)
			defer ticker.Stop()
			pg.runPaymentReplayMaintenance(ticker.C)
		}()
	}
}

func (pg *PaymentGate) runPaymentReplayMaintenance(ticks <-chan time.Time) {
	defer close(pg.replayDone)
	for {
		select {
		case <-pg.replayStop:
			return
		case now, ok := <-ticks:
			if !ok {
				return
			}
			pg.maintainPaymentReplays(now)
		}
	}
}

func (pg *PaymentGate) maintainPaymentReplays(now time.Time) {
	switch pg.paymentReplayState() {
	case paymentReplayUnavailable:
		if err := pg.recoverPaymentReplayStore(now); err != nil {
			pg.logReplayOperationFailure("direct-payment replay protection recovery failed", now, err)
		}
	case paymentReplayAvailable:
		if now.Sub(pg.replayLastCleanup) < directPaymentReplayCleanupEvery {
			return
		}
		pg.replayLastCleanup = now
		if err := pg.rewritePaymentReplays(false); err != nil {
			pg.markPaymentReplayUnavailable()
			pg.logReplayOperationFailure("direct-payment replay cleanup failed", now, err)
		}
	case paymentReplayClosing:
		return
	}
}

func (pg *PaymentGate) recoverPaymentReplayStore(now time.Time) error {
	if pg.paymentReplayState() != paymentReplayUnavailable {
		return nil
	}
	store := pg.currentPaymentReplayStore()
	if store == nil {
		candidate, result, err := openDirectPaymentReplayStoreWithOps(pg.replayDataDir, now, pg.replayFileOps)
		if candidate != nil {
			if pg.installPaymentReplayStore(candidate) {
				store = candidate
			} else {
				_ = candidate.close()
				return nil
			}
		}
		if err != nil {
			return err
		}
		if store == nil {
			return errDirectPaymentReplayStoreUnavailable
		}
		pg.applyPaymentReplayLoad(result)
	} else if !store.recordsLoaded() {
		result, err := store.load(now)
		if err != nil {
			return err
		}
		pg.applyPaymentReplayLoad(result)
	}
	if err := pg.rewritePaymentReplays(true); err != nil {
		return err
	}
	pg.replayStateMu.Lock()
	if pg.replayState == paymentReplayUnavailable {
		pg.replayState = paymentReplayAvailable
		pg.replayLastCleanup = now
	}
	pg.replayStateMu.Unlock()
	return nil
}

func (pg *PaymentGate) rewritePaymentReplays(force bool) error {
	store := pg.currentPaymentReplayStore()
	if store == nil || !store.recordsLoaded() {
		return errDirectPaymentReplayStoreUnavailable
	}
	snapshot := pg.replays.snapshotDirect(0)
	if !force && store.cleanAt(snapshot.version) {
		return nil
	}
	if err := store.rewrite(snapshot, pg.replays.snapshotDirect); err != nil {
		return fmt.Errorf("rewrite the direct-payment replay record: %w", err)
	}
	return nil
}

func (pg *PaymentGate) applyPaymentReplayLoad(result paymentReplayLoadResult) {
	if result.damagedHeader {
		pg.replayCounts.mu.Lock()
		pg.replayCounts.damagedHeaders++
		pg.replayCounts.malformedRecords += result.skipped
		pg.replayCounts.mu.Unlock()
		// A damaged frame can destroy one txid. Its CRC lets us retain every
		// surviving frame, but the destroyed txid may pay once more in retention.
		pg.logger.Warn("damaged direct-payment replay header salvaged", "kept", len(result.records), "skipped", result.skipped)
	} else {
		pg.recordMalformedPaymentReplays(result.skipped)
	}
	pg.replays.restore(result.records)
}

func (pg *PaymentGate) recordMalformedPaymentReplays(skipped uint64) {
	if skipped == 0 {
		return
	}
	pg.replayCounts.mu.Lock()
	pg.replayCounts.malformedRecords += skipped
	pg.replayCounts.mu.Unlock()
	pg.logger.Warn("invalid direct-payment replay records skipped", "records", skipped)
}

func (pg *PaymentGate) logReplayOperationFailure(message string, now time.Time, err error) {
	pg.recordReplayCleanupFailure(now, err)
	if onlyReplayTempCleanup(err) {
		// A cleanup failure alone is warned only by its rate-limited line.
		return
	}
	if errors.Is(err, errDirectPaymentReplayNewerVersion) {
		pg.replayStateMu.Lock()
		warn := !pg.replayNewerWarned
		pg.replayNewerWarned = true
		pg.replayStateMu.Unlock()
		if warn {
			pg.logger.Warn("direct-payment replay record was written by a newer release")
		}
		return
	}
	pg.logger.Warn(message, "error_class", errclass.ErrorClass(err))
}

func (pg *PaymentGate) recordReplayCleanupFailure(now time.Time, err error) {
	if !errors.Is(err, errPaymentReplayTempCleanup) {
		return
	}
	pg.replayCounts.mu.Lock()
	pg.replayCounts.cleanupFailures++
	due := now.Sub(pg.replayCounts.cleanupLogged) >= time.Minute
	if due {
		pg.replayCounts.cleanupLogged = now
	}
	failures := pg.replayCounts.cleanupFailures
	pg.replayCounts.mu.Unlock()
	if due {
		pg.logger.Warn("direct-payment replay temporary-file cleanup failed", "failures_so_far", failures, "error_class", errclass.ErrorClass(errPaymentReplayTempCleanup))
	}
}

// onlyReplayTempCleanup reports whether err is a temp-file cleanup failure
// with no other failure joined to it, however many times it was wrapped.
func onlyReplayTempCleanup(err error) bool {
	for err != nil {
		if err == errPaymentReplayTempCleanup {
			return true
		}
		if _, joined := err.(interface{ Unwrap() []error }); joined {
			return false
		}
		err = errors.Unwrap(err)
	}
	return false
}
