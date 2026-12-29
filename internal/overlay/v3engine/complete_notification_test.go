package v3engine

import (
	"context"
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/syndtr/goleveldb/leveldb"
)

type notifyingCompleteLookup struct {
	engine.LookupService
	entered chan struct{}
	release chan struct{}
}

type selectingCompleteLookup struct {
	engine.LookupService
	selecting func(context.Context) error
}

func (s selectingCompleteLookup) LookupAll(ctx context.Context, _ *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	return nil, 0, true, s.selecting(ctx)
}

func TestCompleteLookupNotificationWhollyInsideSelection(t *testing.T) {
	eng, _ := newTestEngine(t)
	name := topics.UMPLookupServiceName
	inner, _ := eng.GetLookupService(name)
	entered, release := make(chan struct{}), make(chan struct{})
	close(release)
	notifier := &notifyingCompleteLookup{inner, entered, release}
	var view engine.LookupService
	candidate := selectingCompleteLookup{
		LookupService: notifier,
		selecting: func(ctx context.Context) error {
			return view.OutputAdmittedByTopic(ctx, &engine.OutputAdmittedByTopic{Topic: topics.UMPTopicName})
		},
	}
	view = wrapLookup(name, countingLookup{inner: candidate, reg: health.Default})
	eng.RegisterLookupService(name, view)
	all := view.(lookupguard.CompleteService)
	_, _, settled, err := all.LookupAll(t.Context(), &lookup.LookupQuestion{Service: name})
	if err != nil || settled {
		t.Fatalf("settled with a notification wholly inside selection: %t, %v", settled, err)
	}
	// Give the HTTP request its own notification signal.
	notifier.entered = make(chan struct{})
	assertComplete(t, completeLookupRequest(NewHandlers(eng), completeHashQuery, false, "1"), 0, false)
}

func (s notifyingCompleteLookup) LookupAll(context.Context, *lookup.LookupQuestion) ([]lookup.LookupFormula, int, bool, error) {
	return nil, 0, true, nil
}

func (s notifyingCompleteLookup) OutputAdmittedByTopic(context.Context, *engine.OutputAdmittedByTopic) error {
	close(s.entered)
	<-s.release
	return nil
}

func TestCompleteLookupNotificationInFlight(t *testing.T) {
	eng, _ := newTestEngine(t)
	name := topics.UMPLookupServiceName
	inner, _ := eng.GetLookupService(name)
	candidate := notifyingCompleteLookup{inner, make(chan struct{}), make(chan struct{})}
	view := wrapLookup(name, countingLookup{inner: candidate, reg: health.Default})
	eng.RegisterLookupService(name, view)
	done := make(chan error, 1)
	go func() {
		done <- view.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{Topic: topics.UMPTopicName})
	}()
	<-candidate.entered
	w := completeLookupRequest(NewHandlers(eng), completeHashQuery, false, "1")
	all := view.(lookupguard.CompleteService)
	question := &lookup.LookupQuestion{Service: name}
	_, _, pendingSettled, pendingErr := all.LookupAll(t.Context(), question)
	close(candidate.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertComplete(t, w, 0, false)
	if pendingErr != nil || pendingSettled {
		t.Fatalf("settled during notification: %t, %v", pendingSettled, pendingErr)
	}
	_, _, settled, err := all.LookupAll(t.Context(), question)
	if err != nil || !settled {
		t.Fatalf("settled after notification: %t, %v", settled, err)
	}
	assertComplete(t, completeLookupRequest(NewHandlers(eng), completeHashQuery, false, "1"), 0, false)
}

func TestCompleteDeclaredUntrackedAdmissionRequiresDurableDirtyMarker(t *testing.T) {
	fixture := newStallingEngine(t)
	t.Cleanup(health.Default.Reset)
	if err := fixture.lookupDB.SetReadOnly(); err != nil {
		t.Fatal(err)
	}
	coordinator := newIntentCoordinator(fixture.store, nil)
	txid := chainhash.Hash{1}
	err := coordinator.prepare(fixture.declaredService)(t.Context(), &txid, []uint32{0}, nil)
	if !errors.Is(err, leveldb.ErrReadOnly) {
		t.Fatalf("untracked admission preparation returned %v, want read-only refusal", err)
	}
}
