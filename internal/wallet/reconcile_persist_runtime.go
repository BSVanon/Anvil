package wallet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/BSVanon/Anvil/internal/netguard"
)

const (
	reconcilePersistTimeout = 30 * time.Second
	// A COLO-2-sized wallet reads one generation well under two seconds; ten
	// seconds covers the read and retries, after which a restart safely re-walks.
	reconcileRestoreBudget = 10 * time.Second
	// Three consecutive cycle boundaries distinguish a normal overlapping
	// write or shutdown from a wallet that never yields a stable sample.
	reconcilePersistInconclusiveLimit = 3
	// Five reads with four waits give boot writes up to two seconds to finish.
	reconcileRestoreAttempts   = 5
	reconcileRestoreRetryDelay = 500 * time.Millisecond
)

type persistenceGenerationRead struct {
	generation reconcileGeneration
	mutation   uint64
	stable     bool
	err        error
}

func (r *Reconciler) configurePersistence(ctx context.Context, persistence *reconcilePersistence) {
	if persistence == nil || persistence.path == "" || persistence.source == nil {
		return
	}
	r.mu.Lock()
	r.persistence = persistence
	r.mu.Unlock()
	state, err := readSettledState(persistence.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			r.logger.Warn("wallet reconcile settled state was not usable; re-checking", "error_class", netguard.ErrorClass(err))
		}
		r.markRestartRecheck(ctx, persistence.restarting)
		return
	}
	if state.Policy != persistence.policy {
		r.markRestartRecheck(ctx, persistence.restarting)
		return
	}
	for attempt := 0; attempt < reconcileRestoreAttempts; attempt++ {
		read := readPersistenceGeneration(ctx, persistence)
		if read.err != nil {
			r.logger.Warn("wallet reconcile generation could not be checked; re-checking", "error_class", netguard.ErrorClass(read.err))
			r.markRestartRecheck(ctx, persistence.restarting)
			return
		}
		generationMatches := sameGeneration(state.Generation, read.generation)
		if generationMatches && persistence.beforeRestore != nil {
			persistence.beforeRestore()
		}
		if read.stable && !generationMatches {
			r.markRestartRecheck(ctx, persistence.restarting)
			return
		}
		if read.stable {
			r.mu.Lock()
			if read.mutation == persistence.mutationGeneration() && persistence.writesInFlight() == 0 {
				r.restoreSettledLocked(persistence, state, read.generation)
				r.mu.Unlock()
				return
			}
			r.mu.Unlock()
		}
		if attempt+1 == reconcileRestoreAttempts || !waitPersistenceRetry(ctx) {
			r.logger.Warn("wallet reconcile generation stayed busy during restore; re-checking",
				"attempts", reconcileRestoreAttempts)
			r.markRestartRecheck(ctx, persistence.restarting)
			return
		}
	}
}

func (r *Reconciler) restoreSettledLocked(persistence *reconcilePersistence, state *reconcileSettledState, current reconcileGeneration) {
	r.snap = state.Snapshot
	r.snap.Enabled = true
	r.snap.Settled = true
	r.snap.Backlog = 0
	r.snap.BackfillBacklog = 0
	r.snap.Outstanding, r.snap.BackfillOutstanding = 0, 0
	r.fillTerminal, r.fillOutstanding = state.Snapshot.BackfillTerminal, 0
	r.snap.LastCycleFailed = false
	r.snap.RecheckingAfterRestart = false
	r.snap.RepairPasses, r.repairBase = 0, r.snap.PassesCompleted
	r.mainSettled, r.fillSettled = true, true
	if r.reorgStore != nil {
		r.reorgSettled, r.reorgCaught = true, true
	}
	persistence.baseline, persistence.loaded = current, true
	persistence.retryPersist, persistence.inconclusive = false, 0
}

func (r *Reconciler) markRestartRecheck(ctx context.Context, restarting bool) {
	if !restarting {
		return
	}
	pending, pendingErr := r.store.PendingCount(ctx)
	failed, failedErr := r.store.FailedCount(ctx)
	terminal, terminalErr := readTerminalCount(ctx, r.store) // the last full pass's: an estimate
	if terminalErr != nil {
		terminal = 0
	}
	r.mu.Lock()
	r.snap.RecheckingAfterRestart = true
	if pendingErr == nil && failedErr == nil {
		r.fillBacklog = failed
		r.snap.BackfillBacklog = failed
		r.snap.Backlog = pending + failed
		r.seedTerminal(pending, failed, terminal)
	}
	r.mu.Unlock()
}

// checkPersistedGeneration runs before a cycle only while the process is
// relying on a settled marker. A clean changed generation or a hard read error
// clears the restored flags; boundary races and cancellation get a bounded
// number of later cycles in which to produce a clean sample.
func (r *Reconciler) checkPersistedGeneration(ctx context.Context) {
	p := r.persistence
	if p == nil {
		return
	}
	r.mu.Lock()
	if !p.loaded {
		r.mu.Unlock()
		return
	}
	baseline := p.baseline
	r.mu.Unlock()
	read := readPersistenceGeneration(ctx, p)
	if read.err != nil && !errors.Is(read.err, context.Canceled) && !errors.Is(read.err, context.DeadlineExceeded) {
		r.invalidatePersistedGeneration()
		r.logger.Warn("wallet reconcile generation became unreadable; re-checking", "error_class", netguard.ErrorClass(read.err))
		return
	}
	if read.err != nil || !read.stable {
		r.mu.Lock()
		if p.loaded {
			p.inconclusive++
			if p.inconclusive >= reconcilePersistInconclusiveLimit {
				r.invalidatePersistedGenerationLocked()
			}
		}
		r.mu.Unlock()
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !p.loaded {
		return
	}
	p.inconclusive = 0
	if !samePassScope(read.generation, baseline) {
		r.invalidatePersistedGenerationLocked()
	}
}

// persistSettledLocked writes the marker while publish holds r.mu. A wallet
// write race defers the marker without dropping in-memory settlement; the
// commit hook remains armed through retryPersist and the next settled cycle
// retries. Other failures return false so publish stays safe.
func (r *Reconciler) persistSettledLocked(snap ReconcileSnapshot) bool {
	p := r.persistence
	if p == nil {
		return true
	}
	if !snap.Settled || snap.LastCycleFailed {
		return false
	}
	mutation := p.mutationGeneration()
	if p.writesInFlight() != 0 {
		p.retryPersist = true
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), reconcilePersistTimeout)
	defer cancel()
	generation, err := p.source.generation(ctx)
	if err == nil && mutation != p.mutationGeneration() {
		p.retryPersist = true
		return true
	}
	if err != nil {
		r.logger.Warn("wallet reconcile settled state was not saved", "error_class", netguard.ErrorClass(err))
		p.loaded = false
		p.retryPersist, p.inconclusive = false, 0
		_ = os.Remove(p.path)
		return false
	}
	if p.beforePersist != nil {
		p.beforePersist()
	}
	snap.RecheckingAfterRestart = false
	state := reconcileSettledState{
		Version: reconcileSettledVersion, Policy: p.policy, Generation: generation, Snapshot: snap,
	}
	// Remove an older valid marker first. A crash or write failure between the
	// remove and rename is deliberately the safe state: the next boot re-walks.
	if err := os.Remove(p.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		r.logger.Warn("wallet reconcile settled state was not saved", "error_class", netguard.ErrorClass(err))
		p.loaded = false
		p.retryPersist, p.inconclusive = false, 0
		return false
	}
	if err := writeSettledState(p.path, state); err != nil {
		r.logger.Warn("wallet reconcile settled state was not saved", "error_class", netguard.ErrorClass(err))
		p.loaded = false
		p.retryPersist, p.inconclusive = false, 0
		_ = os.Remove(p.path)
		return false
	}
	if mutation != p.mutationGeneration() || p.writesInFlight() != 0 {
		p.retryPersist = true
		_ = os.Remove(p.path)
		return true
	}
	p.baseline, p.loaded = generation, true
	p.retryPersist, p.inconclusive = false, 0
	return true
}

func readPersistenceGeneration(ctx context.Context, p *reconcilePersistence) persistenceGenerationRead {
	mutation := p.mutationGeneration()
	writes := p.writesInFlight()
	generation, err := p.source.generation(ctx)
	afterMutation := p.mutationGeneration()
	return persistenceGenerationRead{
		generation: generation,
		mutation:   afterMutation,
		stable:     err == nil && writes == 0 && p.writesInFlight() == 0 && mutation == afterMutation,
		err:        err,
	}
}

func waitPersistenceRetry(ctx context.Context) bool {
	timer := time.NewTimer(reconcileRestoreRetryDelay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (p *reconcilePersistence) writesInFlight() int64 {
	if p == nil || p.inFlight == nil {
		return 0
	}
	return p.inFlight()
}

func (p *reconcilePersistence) mutationGeneration() uint64 {
	if p == nil || p.mutations == nil {
		return 0
	}
	return p.mutations()
}

func reconcilePersistencePolicy(cfg ReconcileConfig, reorg bool) string {
	return fmt.Sprintf("%s:reorg=%t", reconcilePolicy(cfg), reorg)
}
