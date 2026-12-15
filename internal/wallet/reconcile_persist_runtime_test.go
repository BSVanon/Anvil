package wallet

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/entity"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"
	"gorm.io/gorm"
)

type generationSourceFunc func(context.Context) (reconcileGeneration, error)

func (f generationSourceFunc) generation(ctx context.Context) (reconcileGeneration, error) {
	return f(ctx)
}

func persistenceTestGeneration(suffix string) reconcileGeneration {
	return reconcileGeneration{
		Identity: suffix,
		Pending:  generationPart{Digest: "pending-" + suffix},
		Failed:   generationPart{Digest: "failed-" + suffix},
	}
}

func writePersistenceTestMarker(t *testing.T, generation reconcileGeneration) string {
	t.Helper()
	path := t.TempDir() + "/settled.json"
	if err := writeSettledState(path, reconcileSettledState{
		Version: reconcileSettledVersion, Policy: "test-policy", Generation: generation,
		Snapshot: ReconcileSnapshot{Enabled: true, Settled: true},
	}); err != nil {
		t.Fatal(err)
	}
	return path
}

func configurePersistenceTestReconciler(
	t *testing.T,
	path string,
	source reconcileGenerationSource,
	mutations *atomic.Uint64,
	inFlight *atomic.Int64,
) (*Reconciler, *reconcilePersistence) {
	t.Helper()
	r := &Reconciler{logger: slog.Default(), now: time.Now}
	p := &reconcilePersistence{
		path: path, policy: "test-policy", source: source,
		mutations: mutations.Load, inFlight: inFlight.Load,
	}
	r.configurePersistence(context.Background(), p)
	return r, p
}

func TestSettledMarkerSurvivesNonRelevantWritesAtCycleBoundaries(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	seedTerminalGenerationRow(t, nw, "cycle-boundary-writes")
	startAndWaitSettled(t, nw)
	nw.Close()

	restarted := reopen()
	if err := restarted.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	restarted.reconcile.stop()
	<-restarted.reconcile.done
	r := restarted.reconcile.reconciler
	p := r.persistence
	users, err := restarted.provider.UserEntity().Read().Find(context.Background())
	if err != nil || len(users) != 1 {
		t.Fatalf("find wallet user: count=%d error=%v", len(users), err)
	}

	writeReached, releaseWrite := make(chan struct{}), make(chan struct{})
	const callback = "anvil:test:non-relevant-cycle-write"
	if err := restarted.provider.Database.DB.Callback().Create().
		After("anvil:reconcile:create").Before("gorm:create").Register(callback, func(tx *gorm.DB) {
		if isTransactionMutation(tx) {
			writeReached <- struct{}{}
			<-releaseWrite
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restarted.provider.Database.DB.Callback().Create().Remove(callback) })

	begin := make(chan int)
	written := make(chan error)
	baseSource := p.source
	p.source = generationSourceFunc(func(ctx context.Context) (reconcileGeneration, error) {
		generation, err := baseSource.generation(ctx)
		if p.writesInFlight() != 0 {
			releaseWrite <- struct{}{}
			if writeErr := <-written; writeErr != nil {
				return generation, fmt.Errorf("commit non-relevant wallet write: %w", writeErr)
			}
		}
		return generation, err
	})
	go func() {
		for cycle := range begin {
			txid := fmt.Sprintf("%064x", 910_000+cycle)
			written <- restarted.provider.TransactionEntity().Create(context.Background(), &entity.Transaction{
				UserID: users[0].ID, Status: wdk.TxStatusCompleted, Reference: fmt.Sprintf("boundary-%d", cycle),
				Description: "non-relevant cycle-boundary write", Version: 1, TxID: &txid,
			})
		}
	}()
	t.Cleanup(func() { close(begin) })

	for cycle := 0; cycle < reconcilePersistInconclusiveLimit+2; cycle++ {
		begin <- cycle
		<-writeReached
		r.checkPersistedGeneration(context.Background())
		r.mu.Lock()
		settled := r.snap.Settled
		r.mu.Unlock()
		if !settled {
			t.Fatalf("non-relevant in-flight write invalidated settlement at cycle %d", cycle+1)
		}
		r.mu.Lock()
		persisted := r.persistSettledLocked(r.snap)
		r.mu.Unlock()
		if !persisted {
			t.Fatalf("settled marker was not refreshed after cycle %d", cycle+1)
		}
	}

	restarted.Close()
	afterRestart := reopen()
	if err := afterRestart.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	if snap := afterRestart.ReconcileSnapshot(); !snap.Settled || snap.RepairActive() || snap.RecheckingAfterRestart {
		t.Fatalf("restart did not restore after boundary writes: %+v", snap)
	}
}

func TestCancelledGenerationReadKeepsMarkerRestorable(t *testing.T) {
	generation := persistenceTestGeneration("cancelled-read")
	path := writePersistenceTestMarker(t, generation)
	var mutations atomic.Uint64
	var inFlight atomic.Int64
	source := generationSourceFunc(func(ctx context.Context) (reconcileGeneration, error) {
		if err := ctx.Err(); err != nil {
			return reconcileGeneration{}, err
		}
		return generation, nil
	})
	r, p := configurePersistenceTestReconciler(t, path, source, &mutations, &inFlight)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.checkPersistedGeneration(ctx)
	if !p.loaded || !r.Snapshot().Settled {
		t.Fatal("a cancelled generation read invalidated the restored settlement")
	}

	restarted, restored := configurePersistenceTestReconciler(t, path, source, &mutations, &inFlight)
	if !restored.loaded || !restarted.Snapshot().Settled {
		t.Fatal("the marker was not restorable after a cancelled generation read")
	}
}

func TestConsecutiveInconclusiveGenerationReadsFallBack(t *testing.T) {
	generation := persistenceTestGeneration("bounded-fallback")
	path := writePersistenceTestMarker(t, generation)
	var mutations atomic.Uint64
	var inFlight atomic.Int64
	source := generationSourceFunc(func(context.Context) (reconcileGeneration, error) { return generation, nil })
	r, p := configurePersistenceTestReconciler(t, path, source, &mutations, &inFlight)
	inFlight.Store(1)

	for cycle := 1; cycle <= 2; cycle++ {
		r.checkPersistedGeneration(context.Background())
		if !p.loaded || !r.snap.Settled {
			t.Fatalf("inconclusive read invalidated before the bound at cycle %d", cycle)
		}
	}
	r.checkPersistedGeneration(context.Background())
	if p.loaded || r.snap.Settled {
		t.Fatal("settlement survived the third consecutive inconclusive read")
	}
}

func TestRestoreRetriesInFlightReadThenRestores(t *testing.T) {
	generation := persistenceTestGeneration("restore-retry")
	path := writePersistenceTestMarker(t, generation)
	var mutations atomic.Uint64
	var inFlight atomic.Int64
	var calls atomic.Int64
	inFlight.Store(1)
	source := generationSourceFunc(func(context.Context) (reconcileGeneration, error) {
		if calls.Add(1) == 1 {
			inFlight.Store(0)
		}
		return generation, nil
	})
	r, p := configurePersistenceTestReconciler(t, path, source, &mutations, &inFlight)
	if calls.Load() != 2 || !p.loaded || !r.Snapshot().Settled {
		t.Fatalf("restore calls=%d loaded=%v snapshot=%+v", calls.Load(), p.loaded, r.Snapshot())
	}
}

func TestRestoreRetryRejectsRelevantChange(t *testing.T) {
	before := persistenceTestGeneration("before-relevant-change")
	after := before
	after.Pending = generationPart{Count: 1, HighID: 1, Digest: "new-pending-row"}
	path := writePersistenceTestMarker(t, before)
	var mutations atomic.Uint64
	var inFlight atomic.Int64
	var calls atomic.Int64
	inFlight.Store(1)
	source := generationSourceFunc(func(context.Context) (reconcileGeneration, error) {
		if calls.Add(1) == 1 {
			mutations.Add(1)
			inFlight.Store(0)
			return before, nil
		}
		return after, nil
	})
	r, p := configurePersistenceTestReconciler(t, path, source, &mutations, &inFlight)
	if calls.Load() != 2 || p.loaded || r.Snapshot().Settled {
		t.Fatalf("changed restore calls=%d loaded=%v snapshot=%+v", calls.Load(), p.loaded, r.Snapshot())
	}
}

func TestCancelledRestoreFallsBack(t *testing.T) {
	generation := persistenceTestGeneration("cancelled-restore")
	path := writePersistenceTestMarker(t, generation)
	var mutations atomic.Uint64
	var inFlight atomic.Int64
	source := generationSourceFunc(func(ctx context.Context) (reconcileGeneration, error) {
		return reconcileGeneration{}, ctx.Err()
	})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := &Reconciler{logger: slog.Default(), now: time.Now}
	p := &reconcilePersistence{
		path: path, policy: "test-policy", source: source,
		mutations: mutations.Load, inFlight: inFlight.Load,
	}
	r.configurePersistence(ctx, p)
	if p.loaded || r.Snapshot().Settled {
		t.Fatalf("cancelled boot restore remained settled: loaded=%v snapshot=%+v", p.loaded, r.Snapshot())
	}
}

func TestSettledPublishRetriesMarkerAfterInFlightWrite(t *testing.T) {
	generation := persistenceTestGeneration("persist-retry")
	path := writePersistenceTestMarker(t, generation)
	var mutations atomic.Uint64
	var inFlight atomic.Int64
	source := generationSourceFunc(func(context.Context) (reconcileGeneration, error) { return generation, nil })
	r, p := configurePersistenceTestReconciler(t, path, source, &mutations, &inFlight)
	r.mainSettled, r.fillSettled = true, true
	inFlight.Store(1)
	if snap := r.publish(cycleOutcome{}, nil); !snap.Settled || !p.retryPersist {
		t.Fatalf("in-flight marker refusal dropped settlement: snapshot=%+v retry=%v", snap, p.retryPersist)
	}
	inFlight.Store(0)
	if snap := r.publish(cycleOutcome{}, nil); !snap.Settled || p.retryPersist || !p.loaded {
		t.Fatalf("marker retry did not complete: snapshot=%+v loaded=%v retry=%v", snap, p.loaded, p.retryPersist)
	}
}

func TestRelevantPendingWriteInvalidatesMarkerAndRestartRechecks(t *testing.T) {
	nw, reopen, _ := newRestartableStorageBroadcastWallet(t)
	rowID := seedTerminalGenerationRow(t, nw, "relevant-restart")
	startAndWaitSettled(t, nw)
	nw.Close()

	restored := reopen()
	if err := restored.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	pending := wdk.TxStatusUnproven
	if err := restored.provider.TransactionEntity().Update(context.Background(), &entity.TransactionUpdateSpecification{
		ID: rowID, Status: &pending,
	}); err != nil {
		t.Fatal(err)
	}
	if snap := restored.ReconcileSnapshot(); snap.Settled || !snap.RepairActive() {
		t.Fatalf("relevant pending write did not invalidate immediately: %+v", snap)
	}
	restored.Close()

	afterRestart := reopen()
	if err := afterRestart.StartReconcile(ReconcileConfig{MinAge: time.Nanosecond, Interval: time.Hour}, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	if snap := afterRestart.ReconcileSnapshot(); snap.Settled || !snap.RepairActive() || !snap.RecheckingAfterRestart {
		t.Fatalf("restart restored marker after relevant pending write: %+v", snap)
	}
}
