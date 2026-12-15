package wallet

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

const reconcilePersistTimeout = 30 * time.Second

func (r *Reconciler) configurePersistence(ctx context.Context, persistence *reconcilePersistence) {
	if persistence == nil || persistence.path == "" || persistence.source == nil {
		return
	}
	r.mu.Lock()
	r.persistence = persistence
	r.mu.Unlock()
	mutation := persistence.mutationGeneration()
	state, err := readSettledState(persistence.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			r.logger.Warn("wallet reconcile settled state was not usable; re-checking", "error", err)
		}
		r.markRestartRecheck(ctx, persistence.restarting)
		return
	}
	current, err := persistence.source.generation(ctx)
	if err != nil || state.Policy != persistence.policy || !sameGeneration(state.Generation, current) {
		if err != nil {
			r.logger.Warn("wallet reconcile generation could not be checked; re-checking", "error", err)
		}
		r.markRestartRecheck(ctx, persistence.restarting)
		return
	}
	if persistence.beforeRestore != nil {
		persistence.beforeRestore()
	}

	r.mu.Lock()
	if mutation != persistence.mutationGeneration() || persistence.writesInFlight() != 0 {
		r.mu.Unlock()
		r.markRestartRecheck(ctx, persistence.restarting)
		return
	}
	r.snap = state.Snapshot
	r.snap.Enabled = true
	r.snap.Settled = true
	r.snap.Backlog = 0
	r.snap.BackfillBacklog = 0
	r.snap.LastCycleFailed = false
	r.snap.RecheckingAfterRestart = false
	r.mainSettled, r.fillSettled = true, true
	if r.reorgStore != nil {
		r.reorgSettled, r.reorgCaught = true, true
	}
	persistence.baseline, persistence.loaded = current, true
	r.mu.Unlock()
}

func (r *Reconciler) markRestartRecheck(ctx context.Context, restarting bool) {
	if !restarting {
		return
	}
	pending, pendingErr := r.store.PendingCount(ctx)
	failed, failedErr := r.store.FailedCount(ctx)
	r.mu.Lock()
	r.snap.RecheckingAfterRestart = true
	if pendingErr == nil && failedErr == nil {
		r.fillBacklog = failed
		r.snap.BackfillBacklog = failed
		r.snap.Backlog = pending + failed
	}
	r.mu.Unlock()
}

// checkPersistedGeneration runs before a cycle only while the process is
// relying on a settled marker. A changed or unreadable generation clears all
// three restored pass flags before any caller can observe that cycle's work.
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
	mutation := p.mutationGeneration()
	r.mu.Unlock()
	current, err := p.source.generation(ctx)
	if err == nil && mutation == p.mutationGeneration() && p.writesInFlight() == 0 && samePassScope(current, baseline) {
		return
	}
	r.invalidatePersistedGeneration()
	if err != nil {
		r.logger.Warn("wallet reconcile generation became unreadable; re-checking", "error", err)
	}
}

// persistSettledLocked writes the marker while publish holds r.mu. Snapshot
// readers and wallet mutations therefore cannot observe settlement until the
// marker is durable. It returns false on every failure so publish stays safe.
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
		p.loaded = false
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), reconcilePersistTimeout)
	defer cancel()
	generation, err := p.source.generation(ctx)
	if err != nil || mutation != p.mutationGeneration() {
		if err == nil {
			err = errors.New("wallet changed while settled state was being saved")
		}
		r.logger.Warn("wallet reconcile settled state was not saved", "error", err)
		p.loaded = false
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
		r.logger.Warn("wallet reconcile settled state was not saved", "error", err)
		p.loaded = false
		return false
	}
	if err := writeSettledState(p.path, state); err != nil {
		r.logger.Warn("wallet reconcile settled state was not saved", "error", err)
		p.loaded = false
		_ = os.Remove(p.path)
		return false
	}
	if mutation != p.mutationGeneration() || p.writesInFlight() != 0 {
		p.loaded = false
		_ = os.Remove(p.path)
		return false
	}
	p.baseline, p.loaded = generation, true
	return true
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
