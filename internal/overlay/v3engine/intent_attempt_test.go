package v3engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestSameContextSameTransactionKeepsCrashIntent(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture := newStallingEngineWithBroadcaster(t, rejectingBroadcaster{})
	service := registeredDeclaredService(t, fixture.eng)
	beforeStorage, releaseStorage := make(chan struct{}), make(chan struct{})
	afterStorage, releaseIndex := make(chan struct{}), make(chan struct{})
	fixture.stall.arm("InsertOutputs", func() { close(beforeStorage); <-releaseStorage })
	fixture.stall.armAfter("InsertOutputs", func() { close(afterStorage); <-releaseIndex })
	defer closeIfOpen(releaseStorage)
	defer closeIfOpen(releaseIndex)

	beef := uniqueDeclaredBEEF(t, 41)
	sharedCtx := context.Background()
	memberDone := make(chan error, 1)
	go func() {
		_, err := Submit(
			sharedCtx, fixture.eng,
			overlay.TaggedBEEF{Beef: beef, Topics: []string{commitDeclaredTopic}},
			engine.SubmitModeHistorical,
			nil,
		)
		memberDone <- err
	}()
	<-beforeStorage

	_, publicErr := Submit(
		sharedCtx, fixture.eng,
		overlay.TaggedBEEF{Beef: beef, Topics: []string{commitDeclaredTopic}},
		engine.SubmitModeCurrent,
		nil,
	)
	if publicErr == nil {
		t.Fatal("public submit unexpectedly succeeded")
	}
	pendingAfterFailure, pendingErr := service.PendingIntentCount()

	close(releaseStorage)
	<-afterStorage
	restarted, suggested := restartDeclaredServices(t, fixture)
	restartedService := restarted[commitDeclaredService]
	dirty, dirtyErr := false, error(nil)
	if restartedService != nil {
		dirty, dirtyErr = restartedService.IsDirty()
	}
	close(releaseIndex)
	if err := <-memberDone; err != nil {
		t.Fatal(err)
	}
	if pendingErr != nil || pendingAfterFailure != 1 {
		t.Fatalf("pending after other attempt failed=%d want=1 error=%v", pendingAfterFailure, pendingErr)
	}
	if restartedService == nil || !suggested[commitDeclaredTopic] {
		t.Fatalf("service=%v suggestions=%v", restartedService != nil, suggested)
	}
	if dirtyErr != nil || !dirty {
		t.Fatalf("restarted dirty=%v error=%v", dirty, dirtyErr)
	}
	finalPending, finalErr := service.PendingIntentCount()
	if finalErr != nil || finalPending != 0 {
		t.Fatalf("pending=%d want=0 error=%v coordinator=%s", finalPending, finalErr, coordinatorState(fixture.eng))
	}
}

func TestSameContextSameTransactionFailureCannotRetireSiblingIntent(t *testing.T) {
	const attempts = 32
	fixture := newStallingEngine(t)
	service := registeredDeclaredService(t, fixture.eng)
	sharedCtx := context.Background()
	baseManager, ok := fixture.eng.GetTopicManager(commitDeclaredTopic)
	if !ok {
		t.Fatal("declared manager is not registered")
	}

	barrier := oneFailingManagerBarrier{
		TopicManager: baseManager,
		entered:      make(chan struct{}, attempts),
		releaseFail:  make(chan struct{}),
		releaseOther: make(chan struct{}),
	}
	fixture.eng.RegisterTopicManager(commitDeclaredTopic, &barrier)
	afterStorage, releaseIndex := make(chan struct{}), make(chan struct{})
	fixture.stall.armAfter("InsertOutputs", func() { close(afterStorage); <-releaseIndex })
	beef := uniqueDeclaredBEEF(t, 500)
	errs := make(chan error, attempts)
	for i := 0; i < attempts; i++ {
		go func() {
			_, err := Submit(sharedCtx, fixture.eng, overlay.TaggedBEEF{
				Beef: beef, Topics: []string{commitDeclaredTopic},
			}, engine.SubmitModeHistorical, nil)
			errs <- err
		}()
	}
	for i := 0; i < attempts; i++ {
		<-barrier.entered
	}
	assertPending(t, service, attempts)
	close(barrier.releaseFail)
	if err := <-errs; err == nil {
		t.Fatal("failing submit unexpectedly succeeded")
	}
	assertPending(t, service, attempts-1)
	close(barrier.releaseOther)
	<-afterStorage
	restarted, suggested := restartDeclaredServices(t, fixture)
	restartedService := restarted[commitDeclaredService]
	dirty, err := restartedService.IsDirty()
	if err != nil || !dirty || !suggested[commitDeclaredTopic] {
		t.Fatalf("restart dirty=%v error=%v suggestions=%v", dirty, err, suggested)
	}
	close(releaseIndex)
	for i := 1; i < attempts; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	assertPending(t, service, 0)
}

type mixedBroadcaster struct {
	failures []bool
	next     atomic.Uint32
}

func (b *mixedBroadcaster) Broadcast(tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	index := int(b.next.Add(1) - 1)
	if b.failures[index%len(b.failures)] {
		return nil, &transaction.BroadcastFailure{Code: "unavailable", Description: "broadcast unavailable"}
	}
	return &transaction.BroadcastSuccess{Txid: tx.TxID().String()}, nil
}

func (b *mixedBroadcaster) BroadcastCtx(_ context.Context, tx *transaction.Transaction) (*transaction.BroadcastSuccess, *transaction.BroadcastFailure) {
	return b.Broadcast(tx)
}

type preparedManagerBarrier struct {
	engine.TopicManager
	entered chan struct{}
	release chan struct{}
}

type oneFailingManagerBarrier struct {
	engine.TopicManager
	entered      chan struct{}
	releaseFail  chan struct{}
	releaseOther chan struct{}
	next         atomic.Uint32
}

func (b *oneFailingManagerBarrier) IdentifyAdmissibleOutputs(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash, previous []uint32) (overlay.AdmittanceInstructions, error) {
	instructions, err := b.TopicManager.IdentifyAdmissibleOutputs(ctx, beef, txid, previous)
	if err != nil {
		return instructions, err
	}
	first := b.next.Add(1) == 1
	b.entered <- struct{}{}
	if first {
		<-b.releaseFail
		return overlay.AdmittanceInstructions{}, errors.New("injected same-context manager failure")
	}
	<-b.releaseOther
	return instructions, nil
}

func (b preparedManagerBarrier) IdentifyAdmissibleOutputs(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash, previous []uint32) (overlay.AdmittanceInstructions, error) {
	instructions, err := b.TopicManager.IdentifyAdmissibleOutputs(ctx, beef, txid, previous)
	if err == nil {
		b.entered <- struct{}{}
		<-b.release
	}
	return instructions, err
}

func TestConcurrentSameTransactionAttemptsRemainBoundedUnderMixedFailures(t *testing.T) {
	const attempts = 24
	rng := rand.New(rand.NewSource(390))
	failures := make([]bool, attempts)
	for i := range failures {
		failures[i] = rng.Intn(3) == 0
	}
	failures[0], failures[1] = false, true
	broadcaster := &mixedBroadcaster{failures: failures}
	fixture := newStallingEngineWithBroadcaster(t, broadcaster)
	service := registeredDeclaredService(t, fixture.eng)
	manager, ok := fixture.eng.GetTopicManager(commitDeclaredTopic)
	if !ok {
		t.Fatal("declared manager is not registered")
	}
	barrier := preparedManagerBarrier{TopicManager: manager, entered: make(chan struct{}, attempts), release: make(chan struct{})}
	defer closeIfOpen(barrier.release)
	fixture.eng.RegisterTopicManager(commitDeclaredTopic, barrier)

	beef := uniqueDeclaredBEEF(t, 73)
	errs := make(chan error, attempts)
	for i := 0; i < attempts; i++ {
		go func(i int) {
			ingress := provenance.IngressPublic
			if i%2 != 0 {
				ingress = provenance.IngressMember
			}
			_, err := Submit(
				provenance.WithIngress(context.Background(), ingress),
				fixture.eng,
				overlay.TaggedBEEF{Beef: beef, Topics: []string{commitDeclaredTopic}},
				engine.SubmitModeCurrent,
				nil,
			)
			errs <- err
		}(i)
	}
	for i := 0; i < attempts; i++ {
		<-barrier.entered
	}
	pendingWhileBlocked, pendingErr := service.PendingIntentCount()
	close(barrier.release)
	failuresSeen, successesSeen := 0, 0
	for i := 0; i < attempts; i++ {
		if err := <-errs; err != nil {
			failuresSeen++
		} else {
			successesSeen++
		}
	}
	if failuresSeen == 0 || successesSeen == 0 {
		t.Fatalf("failures=%d successes=%d", failuresSeen, successesSeen)
	}
	if pendingErr != nil || pendingWhileBlocked != attempts {
		t.Fatalf("pending while blocked=%d want=%d error=%v", pendingWhileBlocked, attempts, pendingErr)
	}
	finalPending, finalErr := service.PendingIntentCount()
	if finalErr != nil || finalPending != 0 {
		t.Fatalf("pending=%d want=0 error=%v coordinator=%s", finalPending, finalErr, coordinatorState(fixture.eng))
	}

	_, _, txid, err := transaction.ParseBeef(beef)
	if err != nil {
		t.Fatal(err)
	}
	topic := commitDeclaredTopic
	stored, storageErr := fixture.store.FindOutput(context.Background(), &transaction.Outpoint{Txid: *txid, Index: 0}, &topic, nil, false)
	answer, lookupErr := service.Lookup(context.Background(), &sdklookup.LookupQuestion{Service: commitDeclaredService, Query: json.RawMessage(`{}`)})
	dirty, dirtyErr := service.IsDirty()
	if storageErr != nil && !errors.Is(storageErr, engine.ErrNotFound) || lookupErr != nil || dirtyErr != nil {
		t.Fatalf("storage=%v lookup=%v dirty=%v", storageErr, lookupErr, dirtyErr)
	}
	indexed := answer != nil && len(answer.Formulas) != 0
	if stored != nil && !indexed && !dirty {
		t.Fatal("stored output was neither indexed nor marked dirty")
	}
}

func restartDeclaredServices(t *testing.T, fixture *stallingEngine) (map[string]*declaredlookup.LookupService, map[string]bool) {
	t.Helper()
	var services map[string]*declaredlookup.LookupService
	var suggested map[string]bool
	err := addConfiguredTopics(&Config{
		Storage: fixture.store, LookupDB: fixture.lookupDB, DeclaredDir: fixture.declaredDir, BuiltinTopics: []string{},
		OnDeclaredLoad: func(_ []declared.Loaded, _ []declared.Refused, got map[string]*declaredlookup.LookupService, warnings map[string]bool) {
			services, suggested = got, warnings
		},
	}, nilLogger(), make(map[string]engine.TopicManager), make(map[string]engine.LookupService))
	if err != nil {
		t.Fatal(err)
	}
	return services, suggested
}

func closeIfOpen(ch chan struct{}) {
	select {
	case <-ch:
	default:
		close(ch)
	}
}

func fixtureIntentToken(value byte) declaredlookup.IntentToken {
	var token declaredlookup.IntentToken
	token[0] = value
	return token
}

func coordinatorState(eng *engine.Engine) string {
	storage, ok := eng.Storage.(detachedStorage)
	if !ok || storage.coord == nil {
		return "unavailable"
	}
	coord := storage.coord
	coord.mu.Lock()
	defer coord.mu.Unlock()
	return fmt.Sprintf("active=%d", len(coord.active))
}
