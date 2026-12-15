package wallet

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

func TestRestoreDeadlineFallsBackWithoutBlockedGenerationRead(t *testing.T) {
	generation := persistenceTestGeneration("restore-deadline")
	path := writePersistenceTestMarker(t, generation)
	nw, _ := newStorageBroadcastWallet(t)
	entered := make(chan struct{})
	returned := make(chan struct{})
	source := generationSourceFunc(func(ctx context.Context) (reconcileGeneration, error) {
		close(entered)
		<-ctx.Done()
		close(returned)
		return reconcileGeneration{}, ctx.Err()
	})
	r := newReconciler(nw.reconcileStore(), nw.services, newFakeSpends(), ReconcileConfig{}, nw.reconcile.lines, slog.Default())
	var mutations atomic.Uint64
	var inFlight atomic.Int64
	p := &reconcilePersistence{
		path: path, policy: "test-policy", source: source, restarting: true,
		mutations: mutations.Load, inFlight: inFlight.Load,
	}
	// Cancel explicitly once the read is blocked, so scheduler delay on a
	// loaded -race run can't fail a correct restore; the guards only catch a
	// hang. TestStartReconcileRestoreContextHasBudget covers the production
	// deadline itself.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.configurePersistence(ctx, p)
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("restore never started the generation read")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("restore did not return after its context ended")
	}
	select {
	case <-returned:
	default:
		t.Fatal("generation source remained blocked after restore returned")
	}
	if p.loaded || r.Snapshot().Settled || !r.Snapshot().RecheckingAfterRestart {
		t.Fatalf("deadline restore did not recheck: loaded=%v snapshot=%+v", p.loaded, r.Snapshot())
	}
}

func TestStartReconcileRestoreContextHasBudget(t *testing.T) {
	generation := persistenceTestGeneration("start-restore-budget")
	path := t.TempDir() + "/settled.json"
	cfg := ReconcileConfig{}
	if err := writeSettledState(path, reconcileSettledState{
		Version: reconcileSettledVersion, Policy: reconcilePersistencePolicy(cfg, true), Generation: generation,
		Snapshot: ReconcileSnapshot{Enabled: true, Settled: true},
	}); err != nil {
		t.Fatal(err)
	}
	nw, _ := newStorageBroadcastWallet(t)
	nw.reconcile.settledPath = path
	deadline := make(chan time.Time, 1)
	nw.reconcile.generationSource = generationSourceFunc(func(ctx context.Context) (reconcileGeneration, error) {
		if value, ok := ctx.Deadline(); ok {
			deadline <- value
		}
		return generation, nil
	})
	if err := nw.StartReconcile(cfg, newFakeSpends()); err != nil {
		t.Fatal(err)
	}
	var value time.Time
	select {
	case value = <-deadline:
	default:
		t.Fatal("StartReconcile restore context has no deadline")
	}
	if remaining := time.Until(value); remaining > reconcileRestoreBudget {
		t.Fatalf("restore deadline has %s remaining, exceeds budget %s", remaining, reconcileRestoreBudget)
	}
}

func TestCleanChangedPassScopeInvalidatesPersistedMarker(t *testing.T) {
	baseline := persistenceTestGeneration("changed-pass-scope")
	path := writePersistenceTestMarker(t, baseline)
	var mutations atomic.Uint64
	var inFlight atomic.Int64
	current := baseline
	source := generationSourceFunc(func(context.Context) (reconcileGeneration, error) { return current, nil })
	r, p := configurePersistenceTestReconciler(t, path, source, &mutations, &inFlight)
	current.Pending = generationPart{Count: 1, HighID: 1, Digest: "changed-pending"}
	r.checkPersistedGeneration(context.Background())
	if p.loaded || r.Snapshot().Settled {
		t.Fatalf("clean changed pass scope retained settlement: loaded=%v snapshot=%+v", p.loaded, r.Snapshot())
	}
}

func TestHardGenerationReadErrorInvalidatesPersistedMarker(t *testing.T) {
	generation := persistenceTestGeneration("hard-generation-error")
	path := writePersistenceTestMarker(t, generation)
	var mutations atomic.Uint64
	var inFlight atomic.Int64
	source := generationSourceFunc(func(context.Context) (reconcileGeneration, error) {
		return reconcileGeneration{}, errors.New("disk I/O error")
	})
	r, p := configurePersistenceTestReconciler(t, path, generationSourceFunc(func(context.Context) (reconcileGeneration, error) {
		return generation, nil
	}), &mutations, &inFlight)
	p.source = source
	r.checkPersistedGeneration(context.Background())
	if p.loaded || r.Snapshot().Settled {
		t.Fatalf("hard generation error retained settlement: loaded=%v snapshot=%+v", p.loaded, r.Snapshot())
	}
}
