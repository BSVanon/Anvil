package v3engine

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

const (
	faultAdmitted = "admitted"
	faultSpent    = "spent"
	faultHistory  = "history"
	faultEvicted  = "evicted"
)

type faultingLookup struct {
	engine.LookupService
	callback string
	failAt   int
	calls    int
}

type blockingLookup struct {
	engine.LookupService
	once    sync.Once
	entered chan struct{}
	release chan struct{}
}

func (b *blockingLookup) OutputAdmittedByTopic(ctx context.Context, payload *engine.OutputAdmittedByTopic) error {
	b.once.Do(func() {
		close(b.entered)
		<-b.release
	})
	return b.LookupService.OutputAdmittedByTopic(ctx, payload)
}

func (f *faultingLookup) MarkDirty() error {
	return f.LookupService.(interface{ MarkDirty() error }).MarkDirty()
}

func (f *faultingLookup) DeclaredManager() string {
	return f.LookupService.(interface{ DeclaredManager() string }).DeclaredManager()
}

func (f *faultingLookup) fail(callback string, delegate func() error) error {
	if f.callback == callback {
		f.calls++
		if f.failAt == 0 || f.calls == f.failAt {
			return errors.New("injected declared index write failure")
		}
	}
	return delegate()
}

func (f *faultingLookup) OutputAdmittedByTopic(ctx context.Context, payload *engine.OutputAdmittedByTopic) error {
	return f.fail(faultAdmitted, func() error { return f.LookupService.OutputAdmittedByTopic(ctx, payload) })
}

func (f *faultingLookup) OutputSpent(ctx context.Context, payload *engine.OutputSpent) error {
	return f.fail(faultSpent, func() error { return f.LookupService.OutputSpent(ctx, payload) })
}

func (f *faultingLookup) OutputNoLongerRetainedInHistory(ctx context.Context, outpoint *transaction.Outpoint, topic string) error {
	return f.fail(faultHistory, func() error { return f.LookupService.OutputNoLongerRetainedInHistory(ctx, outpoint, topic) })
}

func (f *faultingLookup) OutputEvicted(ctx context.Context, outpoint *transaction.Outpoint) error {
	return f.fail(faultEvicted, func() error { return f.LookupService.OutputEvicted(ctx, outpoint) })
}

func installDeclaredFault(t *testing.T, eng *engine.Engine, callback string, failAt int) *declaredlookup.LookupService {
	t.Helper()
	registered, ok := eng.GetLookupService(commitDeclaredService)
	if !ok {
		t.Fatal("declared lookup is not registered")
	}
	counted := declaredCountingFixture(t, registered)
	service, ok := counted.inner.(*declaredlookup.LookupService)
	if !ok {
		t.Fatalf("declared lookup type %T", counted.inner)
	}
	counted.inner = &faultingLookup{LookupService: service, callback: callback, failAt: failAt}
	eng.RegisterLookupService(commitDeclaredService, detachedLookup{inner: counted})
	return service
}

func TestEngineSpendAndHistoryFailuresMarkDeclaredNamespaceDirty(t *testing.T) {
	for _, test := range []struct {
		callback string
	}{{faultSpent}, {faultHistory}} {
		t.Run(test.callback, func(t *testing.T) {
			health.Default.Reset()
			defer health.Default.Reset()
			fixture, history := newStallingEngine(t), newCommitFixture(t)
			admitOffer(t, fixture.eng, history)
			service := installDeclaredFault(t, fixture.eng, test.callback, 1)
			_, err := Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
				Beef: history.spendBEEF, Topics: []string{commitDeclaredTopic},
			}, engine.SubmitModeHistorical, nil)
			if err == nil {
				t.Fatal("faulted removal submit succeeded")
			}
			assertPending(t, service, 0)
			assertDirtyAndSuggested(t, service)
		})
	}
}

func TestEngineRegisteredEvictionFailureMarksDeclaredNamespaceDirty(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture, history := newStallingEngine(t), newCommitFixture(t)
	admitOffer(t, fixture.eng, history)
	service := installDeclaredFault(t, fixture.eng, faultEvicted, 1)
	registered, _ := fixture.eng.GetLookupService(commitDeclaredService)
	if err := registered.OutputEvicted(context.Background(), &transaction.Outpoint{Txid: *history.offer.TxID(), Index: 0}); err == nil {
		t.Fatal("faulted eviction succeeded")
	}
	assertDirtyAndSuggested(t, service)
}

func TestEngineMultiOutputSecondIndexFailureRetiresIntentsAndMarksDirty(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture := newStallingEngine(t)
	service := installDeclaredFault(t, fixture.eng, faultAdmitted, 2)
	lock := script.Script{script.OpTRUE}
	tx := overlaytest.SpendingTx(t,
		&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1},
		&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1},
	)
	_, err := Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
		Beef: encodeFixtureBEEF(t, tx, true), Topics: []string{commitDeclaredTopic},
	}, engine.SubmitModeHistorical, nil)
	if err == nil {
		t.Fatal("second index failure did not fail submit")
	}
	assertPending(t, service, 0)
	assertDirtyAndSuggested(t, service)
}

func TestEngineNormalSubmitLeavesNoPendingIntent(t *testing.T) {
	fixture, history := newStallingEngine(t), newCommitFixture(t)
	admitOffer(t, fixture.eng, history)
	service := registeredDeclaredService(t, fixture.eng)
	assertPending(t, service, 0)
	if _, err := Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
		Beef: history.spendBEEF, Topics: []string{commitDeclaredTopic},
	}, engine.SubmitModeHistorical, nil); err != nil {
		t.Fatal(err)
	}
	assertPending(t, service, 0)
}

func TestEngineIntentCountIsBoundedByInFlightAdmissions(t *testing.T) {
	fixture := newStallingEngine(t)
	registered, _ := fixture.eng.GetLookupService(commitDeclaredService)
	counted := declaredCountingFixture(t, registered)
	service := counted.inner.(*declaredlookup.LookupService)
	blocker := &blockingLookup{
		LookupService: service, entered: make(chan struct{}), release: make(chan struct{}),
	}
	counted.inner = blocker
	fixture.eng.RegisterLookupService(commitDeclaredService, detachedLookup{inner: counted})
	lock := script.Script{script.OpTRUE}
	tx := overlaytest.SpendingTx(t,
		&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1},
		&transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1},
	)
	beef := encodeFixtureBEEF(t, tx, true)
	done := make(chan error, 1)
	go func() {
		_, err := Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
			Beef: beef, Topics: []string{commitDeclaredTopic},
		}, engine.SubmitModeHistorical, nil)
		done <- err
	}()
	<-blocker.entered
	assertPending(t, service, 2)
	close(blocker.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertPending(t, service, 0)
}

func TestCrashAfterStorageBeforeIndexFlagsNamespaceAtNextBoot(t *testing.T) {
	fixture, history := newStallingEngine(t), newCommitFixture(t)
	service := registeredDeclaredService(t, fixture.eng)
	txid := history.offer.TxID()
	if err := service.PrepareTransitions(txid, fixtureIntentToken(1), []uint32{0}, nil); err != nil {
		t.Fatal(err)
	}
	beef, _, _, err := transaction.ParseBeef(history.offerBEEF)
	if err != nil {
		t.Fatal(err)
	}
	if err := fixture.store.InsertOutputs(context.Background(), commitDeclaredTopic, txid, []uint32{0}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	var services map[string]*declaredlookup.LookupService
	var suggested map[string]bool
	err = addConfiguredTopics(&Config{
		Storage: fixture.store, LookupDB: fixture.lookupDB, DeclaredDir: fixture.declaredDir, BuiltinTopics: []string{},
		OnDeclaredLoad: func(_ []declared.Loaded, _ []declared.Refused, got map[string]*declaredlookup.LookupService, warnings map[string]bool) {
			services, suggested = got, warnings
		},
	}, nilLogger(), make(map[string]engine.TopicManager), make(map[string]engine.LookupService))
	if err != nil {
		t.Fatal(err)
	}
	restarted := services[commitDeclaredService]
	if restarted == nil || !suggested[commitDeclaredTopic] {
		t.Fatalf("service=%v suggestions=%v", restarted != nil, suggested)
	}
	if dirty, err := restarted.IsDirty(); err != nil || !dirty {
		t.Fatalf("dirty=%v error=%v", dirty, err)
	}
}

func declaredCountingFixture(t *testing.T, registered engine.LookupService) countingLookup {
	t.Helper()
	view, ok := registered.(detachedCompleteLookup)
	if !ok {
		t.Fatalf("registered lookup type %T, want detached complete lookup", registered)
	}
	return view.complete.countingLookup
}

func registeredDeclaredService(t *testing.T, eng *engine.Engine) *declaredlookup.LookupService {
	t.Helper()
	registered, _ := eng.GetLookupService(commitDeclaredService)
	counted := declaredCountingFixture(t, registered)
	return counted.inner.(*declaredlookup.LookupService)
}

func assertPending(t *testing.T, service *declaredlookup.LookupService, want int) {
	t.Helper()
	got, err := service.PendingIntentCount()
	if err != nil || got != want {
		t.Fatalf("pending=%d want=%d error=%v", got, want, err)
	}
}

func assertDirtyAndSuggested(t *testing.T, service *declaredlookup.LookupService) {
	t.Helper()
	dirty, err := service.IsDirty()
	if err != nil || !dirty {
		t.Fatalf("dirty=%v error=%v", dirty, err)
	}
	if got := health.Default.Snapshot().DeclaredReindexSuggested; len(got) != 1 || got[0] != commitDeclaredTopic {
		t.Fatalf("live suggestions=%v", got)
	}
}
