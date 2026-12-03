package v3engine

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type rejectingBroadcaster struct{}

func (rejectingBroadcaster) Broadcast(*transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	return nil, &transaction.BroadcastFailure{Code: "unavailable", Description: "broadcast unavailable"}
}

func (b rejectingBroadcaster) BroadcastCtx(context.Context, *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	return b.Broadcast(nil)
}

type panickingLookup struct{ engine.LookupService }

func (p panickingLookup) OutputAdmittedByTopic(context.Context, *engine.OutputAdmittedByTopic) error {
	panic("injected declared index panic")
}

func (p panickingLookup) MarkDirty() error {
	return p.LookupService.(interface{ MarkDirty() error }).MarkDirty()
}

func (p panickingLookup) DeclaredManager() string {
	return p.LookupService.(interface{ DeclaredManager() string }).DeclaredManager()
}

type admissionBarrier struct {
	engine.LookupService
	entered chan struct{}
	release chan struct{}
}

func (b admissionBarrier) OutputAdmittedByTopic(ctx context.Context, payload *engine.OutputAdmittedByTopic) error {
	b.entered <- struct{}{}
	<-b.release
	return b.LookupService.OutputAdmittedByTopic(ctx, payload)
}

func uniqueDeclaredBEEF(t *testing.T, unique uint64) []byte {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &lock, Satoshis: unique + 1})
	return encodeFixtureBEEF(t, tx, true)
}

func TestFailedBroadcastsRetireAllSubmitIntents(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture := newStallingEngineWithBroadcaster(t, rejectingBroadcaster{})
	service := registeredDeclaredService(t, fixture.eng)
	for i := 0; i < 100; i++ {
		_, err := Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
			Beef: uniqueDeclaredBEEF(t, uint64(i)), Topics: []string{commitDeclaredTopic},
		}, engine.SubmitModeCurrent, nil)
		if err == nil {
			t.Fatalf("submit %d unexpectedly succeeded", i)
		}
	}
	assertPending(t, service, 0)
	if dirty, err := service.IsDirty(); err != nil || dirty {
		t.Fatalf("dirty=%v error=%v", dirty, err)
	}
	if got := health.Default.Snapshot().DeclaredReindexSuggested; len(got) != 0 {
		t.Fatalf("live suggestions=%v", got)
	}
}

func TestRepeatedIndexFailuresRetireAllSubmitIntents(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture := newStallingEngine(t)
	service := installDeclaredFault(t, fixture.eng, faultAdmitted, 0)
	for i := 0; i < 12; i++ {
		_, err := Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
			Beef: uniqueDeclaredBEEF(t, uint64(i)), Topics: []string{commitDeclaredTopic},
		}, engine.SubmitModeHistorical, nil)
		if err == nil {
			t.Fatalf("submit %d unexpectedly succeeded", i)
		}
	}
	assertPending(t, service, 0)
	assertDirtyAndSuggested(t, service)
}

func TestIndexPanicRetiresStoredSubmitIntent(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture := newStallingEngine(t)
	registered, _ := fixture.eng.GetLookupService(commitDeclaredService)
	detached := registered.(detachedLookup)
	counted := detached.inner.(countingLookup)
	service := counted.inner.(*lookup.LookupService)
	counted.inner = panickingLookup{LookupService: service}
	fixture.eng.RegisterLookupService(commitDeclaredService, detachedLookup{inner: counted})

	func() {
		defer func() {
			if recovered := recover(); recovered == nil {
				t.Error("submit did not panic")
			}
		}()
		_, _ = Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
			Beef: uniqueDeclaredBEEF(t, 1), Topics: []string{commitDeclaredTopic},
		}, engine.SubmitModeHistorical, nil)
	}()
	assertPending(t, service, 0)
	assertDirtyAndSuggested(t, service)
}

func TestStoragePanicRetiresStoredSubmitIntent(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture := newStallingEngine(t)
	service := registeredDeclaredService(t, fixture.eng)
	fixture.stall.armAfter("InsertOutputs", func() { panic("injected storage panic") })
	func() {
		defer func() {
			if recovered := recover(); recovered == nil {
				t.Error("submit did not panic")
			}
		}()
		_, _ = Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
			Beef: uniqueDeclaredBEEF(t, 1), Topics: []string{commitDeclaredTopic},
		}, engine.SubmitModeHistorical, nil)
	}()
	assertPending(t, service, 0)
	assertDirtyAndSuggested(t, service)
}

func TestIntentCountTracksOnlyBlockedSubmits(t *testing.T) {
	fixture := newStallingEngine(t)
	registered, _ := fixture.eng.GetLookupService(commitDeclaredService)
	detached := registered.(detachedLookup)
	counted := detached.inner.(countingLookup)
	service := counted.inner.(*lookup.LookupService)
	const submits = 8
	barrier := admissionBarrier{
		LookupService: service, entered: make(chan struct{}, submits), release: make(chan struct{}),
	}
	counted.inner = barrier
	fixture.eng.RegisterLookupService(commitDeclaredService, detachedLookup{inner: counted})

	errs := make(chan error, submits)
	var started sync.WaitGroup
	started.Add(submits)
	for i := 0; i < submits; i++ {
		go func(i int) {
			started.Done()
			_, err := Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
				Beef: uniqueDeclaredBEEF(t, uint64(i)), Topics: []string{commitDeclaredTopic},
			}, engine.SubmitModeHistorical, nil)
			errs <- err
		}(i)
	}
	started.Wait()
	for i := 0; i < submits; i++ {
		<-barrier.entered
	}
	assertPending(t, service, submits)
	close(barrier.release)
	for i := 0; i < submits; i++ {
		if err := <-errs; err != nil {
			t.Fatal(fmt.Errorf("submit failed: %w", err))
		}
	}
	assertPending(t, service, 0)
}

func TestAdmissionPreflightDoesNotCreateSubmitIntent(t *testing.T) {
	fixture := newStallingEngine(t)
	service := registeredDeclaredService(t, fixture.eng)
	raw := uniqueDeclaredBEEF(t, 1)
	beef, _, txid, err := transaction.ParseBeef(raw)
	if err != nil {
		t.Fatal(err)
	}
	manager, ok := fixture.eng.GetTopicManager(commitDeclaredTopic)
	if !ok {
		t.Fatal("declared manager is not registered")
	}
	instructions, err := manager.IdentifyAdmissibleOutputs(context.Background(), beef, txid, nil)
	if err != nil || len(instructions.OutputsToAdmit) != 1 {
		t.Fatalf("outputs=%v error=%v", instructions.OutputsToAdmit, err)
	}
	assertPending(t, service, 0)
}

func TestLaterTopicReadFailureRetiresEarlierIntent(t *testing.T) {
	fixture := newStallingEngine(t)
	service := registeredDeclaredService(t, fixture.eng)
	fixture.stall.failFindOutputs(commitTopics[1])
	_, err := Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
		Beef: uniqueDeclaredBEEF(t, 1), Topics: commitTopics,
	}, engine.SubmitModeHistorical, nil)
	if err == nil {
		t.Fatal("submit unexpectedly succeeded")
	}
	assertPending(t, service, 0)
	if dirty, err := service.IsDirty(); err != nil || dirty {
		t.Fatalf("dirty=%v error=%v", dirty, err)
	}
}
