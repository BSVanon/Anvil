package v3engine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type terminalTopicManager struct {
	engine.TopicManager
	panics bool
}

func (m terminalTopicManager) IdentifyAdmissibleOutputs(context.Context, *transaction.Beef, *chainhash.Hash, []uint32) (overlay.AdmittanceInstructions, error) {
	if m.panics {
		panic("injected later manager panic")
	}
	return overlay.AdmittanceInstructions{}, errors.New("injected later manager error")
}

func TestLaterTopicManagerFailureRetiresEarlierTopicIntent(t *testing.T) {
	for _, test := range []struct {
		name   string
		panics bool
	}{{name: "error"}, {name: "panic", panics: true}} {
		t.Run(test.name, func(t *testing.T) {
			fixture := newStallingEngine(t)
			service := registeredDeclaredService(t, fixture.eng)
			later, ok := fixture.eng.GetTopicManager(commitTopics[1])
			if !ok {
				t.Fatal("later manager is not registered")
			}
			fixture.eng.RegisterTopicManager(commitTopics[1], terminalTopicManager{TopicManager: later, panics: test.panics})

			func() {
				defer func() {
					recovered := recover()
					if test.panics != (recovered != nil) {
						t.Errorf("panic=%v want=%v", recovered, test.panics)
					}
				}()
				_, err := Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
					Beef: uniqueDeclaredBEEF(t, 101), Topics: commitTopics,
				}, engine.SubmitModeHistorical, nil)
				if !test.panics && err == nil {
					t.Error("submit unexpectedly succeeded")
				}
			}()
			assertPending(t, service, 0)
			if dirty, err := service.IsDirty(); err != nil || dirty {
				t.Fatalf("dirty=%v error=%v", dirty, err)
			}
		})
	}
}

func TestOwedReadPanicRetiresSubmitAttempt(t *testing.T) {
	fixture := newStallingEngine(t)
	completion := completionFor(fixture.eng)
	completion.store = nil
	tagged := overlay.TaggedBEEF{
		Beef: uniqueDeclaredBEEF(t, 199), Topics: []string{commitDeclaredTopic},
	}
	require.Panics(t, func() {
		_, _ = Submit(t.Context(), fixture.eng, tagged, engine.SubmitModeHistorical, nil)
	})
	completion.coord.mu.Lock()
	defer completion.coord.mu.Unlock()
	require.Empty(t, completion.coord.active)
}

type lookupVisitProbe struct {
	engine.LookupService
	calls atomic.Int32
}

func (p *lookupVisitProbe) OutputAdmittedByTopic(ctx context.Context, payload *engine.OutputAdmittedByTopic) error {
	p.calls.Add(1)
	return p.LookupService.OutputAdmittedByTopic(ctx, payload)
}

type failingOtherLookup struct {
	engine.LookupService
	probe       *lookupVisitProbe
	firstVisits atomic.Int32
}

func (f *failingOtherLookup) OutputAdmittedByTopic(context.Context, *engine.OutputAdmittedByTopic) error {
	f.firstVisits.CompareAndSwap(-1, f.probe.calls.Load())
	return errors.New("injected other lookup failure")
}

func TestOtherLookupFailureBeforeDeclaredReconcilesAttempt(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture := newStallingEngine(t)
	service := registeredDeclaredService(t, fixture.eng)
	registered, ok := fixture.eng.GetLookupService(commitDeclaredService)
	if !ok {
		t.Fatal("declared lookup is not registered")
	}
	probe := &lookupVisitProbe{LookupService: registered}
	fixture.eng.RegisterLookupService(commitDeclaredService, probe)
	failing := &failingOtherLookup{LookupService: registered, probe: probe}
	fixture.eng.RegisterLookupService("ls_injected_failure", failing)

	foundFirst := false
	var lastTxid *chainhash.Hash
	for i := 0; i < 128; i++ {
		before := probe.calls.Load()
		failing.firstVisits.Store(-1)
		beef := uniqueDeclaredBEEF(t, uint64(200+i))
		_, _, txid, err := transaction.ParseBeef(beef)
		require.NoError(t, err)
		lastTxid = txid
		_, err = Submit(context.Background(), fixture.eng, overlay.TaggedBEEF{
			Beef: beef, Topics: []string{commitDeclaredTopic},
		}, engine.SubmitModeHistorical, nil)
		if err == nil {
			t.Fatal("submit unexpectedly succeeded")
		}
		if failing.firstVisits.Load() == before {
			foundFirst = true
			break
		}
	}
	if !foundFirst {
		t.Fatal("injected lookup was never visited before the declared lookup")
	}
	assertCleanAndOwed(t, fixture, service, lastTxid, 0)
}

type submittingGASPStorage struct {
	gasp.Storage
	eng    *engine.Engine
	tagged overlay.TaggedBEEF
}

func (s submittingGASPStorage) FinalizeGraph(ctx context.Context, _ *transaction.Outpoint) error {
	_, err := s.eng.Submit(ctx, s.tagged, engine.SubmitModeHistorical, nil)
	return err
}

func TestGASPFinalizeFailureReconcilesAttempt(t *testing.T) {
	fixture := newStallingEngine(t)
	service := registeredDeclaredService(t, fixture.eng)
	later, ok := fixture.eng.GetTopicManager(commitTopics[1])
	if !ok {
		t.Fatal("later manager is not registered")
	}
	fixture.eng.RegisterTopicManager(commitTopics[1], terminalTopicManager{TopicManager: later})
	storage := submitFinallyGASPStorage{
		inner: submittingGASPStorage{eng: fixture.eng, tagged: overlay.TaggedBEEF{
			Beef: uniqueDeclaredBEEF(t, 301), Topics: commitTopics,
		}},
		eng: fixture.eng,
	}
	if err := storage.FinalizeGraph(context.Background(), nil); err == nil {
		t.Fatal("FinalizeGraph unexpectedly succeeded")
	}
	assertPending(t, service, 0)
}

func TestMissingAttemptTokenMarksDeclaredNamespaceDirty(t *testing.T) {
	health.Default.Reset()
	defer health.Default.Reset()
	fixture := newStallingEngine(t)
	service := registeredDeclaredService(t, fixture.eng)
	if _, err := fixture.eng.Submit(context.Background(), overlay.TaggedBEEF{
		Beef: uniqueDeclaredBEEF(t, 401), Topics: []string{commitDeclaredTopic},
	}, engine.SubmitModeHistorical, nil); err != nil {
		t.Fatal(err)
	}
	assertPending(t, service, 0)
	assertDirtyAndSuggested(t, service)
}
