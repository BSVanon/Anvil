package api

import (
	"errors"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

const (
	directPaymentReplayRetryEvery   = time.Minute
	directPaymentReplayCleanupEvery = time.Hour
	// directPaymentReplayShutdownTimeout covers the 20-second ARC submit,
	// the 5-second durable-append deadline, and a 5-second scheduling margin.
	directPaymentReplayShutdownTimeout = 30 * time.Second
	// Filesystem calls cannot be cancelled. Five seconds lets ordinary cleanup
	// finish while keeping total shutdown bounded when a kernel call is stuck;
	// a call already in the kernel may complete later as the process exits.
	directPaymentReplayMaintenanceStopTimeout = 5 * time.Second
)

// A paid request never waits longer than this for its synced append. A var lets
// the latency test shorten the deadline without making production less safe.
var directPaymentReplayAppendTimeout = 5 * time.Second

type paymentReplayState uint8

const (
	paymentReplayAvailable paymentReplayState = iota
	paymentReplayUnavailable
	paymentReplayClosing
)

func (pg *PaymentGate) currentPaymentReplayStore() *directPaymentReplayStore {
	pg.replayStateMu.Lock()
	defer pg.replayStateMu.Unlock()
	return pg.replayStore
}

func (pg *PaymentGate) installPaymentReplayStore(store *directPaymentReplayStore) bool {
	pg.replayStateMu.Lock()
	defer pg.replayStateMu.Unlock()
	if pg.replayState != paymentReplayUnavailable || pg.replayStore != nil {
		return false
	}
	pg.replayStore = store
	return true
}

func (pg *PaymentGate) directPaymentReplayAvailable() bool {
	pg.replayStateMu.Lock()
	defer pg.replayStateMu.Unlock()
	return pg.replayState == paymentReplayAvailable
}

func (pg *PaymentGate) paymentReplayState() paymentReplayState {
	pg.replayStateMu.Lock()
	defer pg.replayStateMu.Unlock()
	return pg.replayState
}

func (pg *PaymentGate) setPaymentReplayState(state paymentReplayState) {
	pg.replayStateMu.Lock()
	pg.replayState = state
	pg.replayStateMu.Unlock()
}

func (pg *PaymentGate) markPaymentReplayUnavailable() {
	pg.replayStateMu.Lock()
	if !pg.replayMemoryOnly && pg.replayState != paymentReplayClosing {
		pg.replayState = paymentReplayUnavailable
	}
	pg.replayStateMu.Unlock()
}

// claimDirectReplay makes availability and the replay-set claim one atomic
// admission decision with respect to Close.
func (pg *PaymentGate) claimDirectReplay(txid chainhash.Hash) paymentReplayClaim {
	pg.replayStateMu.Lock()
	defer pg.replayStateMu.Unlock()
	if pg.replayState != paymentReplayAvailable {
		return replayUnavailable
	}
	claim := pg.replays.claim(txid)
	if claim == replayClaimed {
		if pg.directClaims == 0 {
			pg.directClaimsDone = make(chan struct{})
		}
		pg.directClaims++
	}
	return claim
}

// Serialize the capacity refusal's binding with admission for the same txid.
func (pg *PaymentGate) keepDirectCapacityBinding(txid chainhash.Hash, binding string, payees []Payee) (mismatch bool) {
	s := pg.replays
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, accepted := s.accepted[txid]; accepted {
		return true
	}
	if s.inFlightLocked(txid) {
		return false
	}
	return pg.recoveries.keepCapacityBinding(txid, binding, payees)
}

func (pg *PaymentGate) releaseDirectReplayClaim() {
	pg.replayStateMu.Lock()
	defer pg.replayStateMu.Unlock()
	if pg.directClaims == 0 {
		return
	}
	pg.directClaims--
	if pg.directClaims == 0 {
		close(pg.directClaimsDone)
	}
}

func (pg *PaymentGate) finishDirectReplay(txid chainhash.Hash, accepted bool) {
	defer pg.releaseDirectReplayClaim()
	if !accepted {
		pg.replays.end(txid, false)
		return
	}
	acceptedAt := pg.replays.now()
	tip := pg.replays.currentTip()
	pg.replays.endDirectAt(txid, true, acceptedAt, tip)
	if pg.replayMemoryOnly {
		return
	}
	store := pg.currentPaymentReplayStore()
	if store == nil {
		pg.logReplayWriteFailure(acceptedAt, errDirectPaymentReplayStoreUnavailable)
		pg.markPaymentReplayUnavailable()
		return
	}
	// verifyDirectPaymentBound still holds one of maxDirectPaymentSubmits slots
	// until this deferred finish returns. If a filesystem call never returns,
	// at most those 16 callers can leave append goroutines queued; the first
	// timeout makes the state unavailable and admits no more direct claims.
	done := make(chan error, 1)
	go func() {
		done <- store.put(persistedPaymentReplay{txid: txid, acceptedAt: acceptedAt, headerTip: tip})
	}()
	timer := time.NewTimer(directPaymentReplayAppendTimeout)
	defer timer.Stop()
	var err error
	select {
	case err = <-done:
	case <-timer.C:
		err = errors.New("direct-payment replay append timed out")
	}
	if err != nil {
		pg.logReplayWriteFailure(acceptedAt, err)
		pg.markPaymentReplayUnavailable()
	}
}

func (pg *PaymentGate) logReplayWriteFailure(now time.Time, err error) {
	pg.replayCounts.mu.Lock()
	pg.replayCounts.writeFailures++
	due := now.Sub(pg.replayCounts.writeFailureLogged) >= time.Minute
	if due {
		pg.replayCounts.writeFailureLogged = now
	}
	failures := pg.replayCounts.writeFailures
	pg.replayCounts.mu.Unlock()
	if due {
		pg.logger.Warn("direct-payment replay record write failed", "failures_so_far", failures, "error_class", netguard.ErrorClass(err))
	}
}

func (pg *PaymentGate) closePaymentReplayStore() {
	if pg == nil {
		return
	}
	pg.replayStopOnce.Do(func() {
		pg.replayStateMu.Lock()
		store := pg.replayStore
		if store != nil {
			store.stopMaintenance()
		}
		pg.replayState = paymentReplayClosing
		drained := pg.directClaimsDone
		pg.replayStateMu.Unlock()
		if pg.replayStop != nil {
			close(pg.replayStop)
		}
		warned := false
		warn := func() {
			if !warned {
				warned = true
				pg.logger.Warn("direct-payment replay shutdown wait expired")
			}
		}
		if drained != nil {
			timer := time.NewTimer(directPaymentReplayShutdownTimeout)
			select {
			case <-drained:
				timer.Stop()
			case <-timer.C:
				warn()
			}
		}

		closeDone := make(chan struct{})
		go func() {
			if store != nil {
				if err := store.close(); err != nil {
					pg.logReplayOperationFailure("close the direct-payment replay record failed", pg.replays.now(), err)
				}
			}
			close(closeDone)
		}()
		allStopped := make(chan struct{})
		go func() {
			if pg.replayDone != nil {
				<-pg.replayDone
			}
			<-closeDone
			close(allStopped)
		}()
		timer := time.NewTimer(directPaymentReplayMaintenanceStopTimeout)
		select {
		case <-allStopped:
			timer.Stop()
		case <-timer.C:
			warn()
		}
	})
}
