package main

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	sdklookup "github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

// Place a barrier or error at a single admission callback. Every other
// notification follows the registered production service.
type submitTAdmissionObserver struct {
	engine.LookupService
	topic string
	point transaction.Outpoint
	admit func(context.Context, *engine.OutputAdmittedByTopic) error
}

func (s *submitTAdmissionObserver) RetainsSpent() bool {
	service, ok := s.LookupService.(interface{ RetainsSpent() bool })
	return ok && service.RetainsSpent()
}

type submitTCompleteAdmissionObserver struct {
	*submitTAdmissionObserver
	lookupguard.CompleteService
}

func (s submitTCompleteAdmissionObserver) CompleteExact(q *sdklookup.LookupQuestion) bool {
	exact, ok := s.LookupService.(interface {
		CompleteExact(*sdklookup.LookupQuestion) bool
	})
	return ok && exact.CompleteExact(q)
}

func (s *submitTAdmissionObserver) OutputAdmittedByTopic(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
	if event.Topic == s.topic && event.OutputIndex == s.point.Index {
		_, _, id, err := transaction.ParseBeef(event.AtomicBEEF)
		if err == nil && *id == s.point.Txid {
			return s.admit(ctx, event)
		}
	}
	return s.LookupService.OutputAdmittedByTopic(ctx, event)
}

func submitTDeclaredNode(t *testing.T, retain bool) *faultNode {
	t.Helper()
	submitTSetup(t)
	dir := t.TempDir()
	submitTDeclaration(t, dir, retain)
	n := newFaultNode(t, dir, newFaultNetwork(t), false)
	submitTMarkSynced(n, submitTDeclared)
	return n
}

func submitTObserveAdmission(t *testing.T, n *faultNode, service, topic string, point transaction.Outpoint) *submitTAdmissionObserver {
	t.Helper()
	lookup, ok := n.rt.v3Eng.GetLookupService(service)
	require.True(t, ok, "%s is not registered", service)
	probe := &submitTAdmissionObserver{LookupService: lookup, topic: topic, point: point}
	if all, ok := lookup.(lookupguard.CompleteService); ok {
		n.rt.v3Eng.RegisterLookupService(service, submitTCompleteAdmissionObserver{probe, all})
	} else {
		n.rt.v3Eng.RegisterLookupService(service, probe)
	}
	return probe
}

func submitTSendHistorical(t *testing.T, n *faultNode, topic string, tx *transaction.Transaction) error {
	t.Helper()
	_, err := n.submit(t.Context(), tx, []string{topic}, engine.SubmitModeHistorical, false, nil)
	return err
}

func submitTDeclaredReady(n *faultNode) error {
	answers := submitTRead(n, submitTService)
	return faultCheckRule("ER8", "declared namespace is pending or dirty",
		slices.IndexFunc(answers, func(answer faultResponse) bool { return answer.Complete != "true" }) < 0)
}

func submitTDeclaredResume(t *testing.T, subject string) error {
	run := func(t *testing.T, disturb bool) error {
		n := submitTDeclaredNode(t, false)
		tx := submitTTx(t, 2000)
		point := identityTPoint(tx, 0)
		send := func() faultResponse { return n.submitHTTP("/submit", tx, submitTDeclared) }
		if !disturb {
			require.Equal(t, http.StatusOK, send().Status)
			if subject == "skip-deleted" {
				spender := submitTSpend(tx, submitTOutput(1000, script.OpFALSE))
				require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, spender))
				require.False(t, n.stored(submitTDeclared, point).Found)
			}
			return submitTDeclaredReady(n)
		}
		if subject == "race" {
			submitTDeclaredRace(t, n, send)
			require.True(t, n.stored(submitTDeclared, point).Found)
			return submitTDeclaredRestart(t, n, point, true)
		}
		probe := submitTObserveAdmission(t, n, submitTService, submitTDeclared, point)
		var attempts int
		var terminal error
		probe.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
			attempts++
			if attempts == 1 || subject == "skip-deleted" {
				return submitTCallbackError
			}
			bad := *event
			bad.OutputIndex = 100
			terminal = probe.LookupService.OutputAdmittedByTopic(ctx, &bad)
			return terminal
		}
		first := send()
		if subject == "abandon" {
			require.NotEqual(t, http.StatusOK, first.Status)
			require.Error(t, terminal, "real declared service did not reject the replay")
		}
		require.Positive(t, attempts)
		require.True(t, n.stored(submitTDeclared, point).Found)
		if subject == "skip-deleted" {
			spender := submitTSpend(tx, submitTOutput(1000, script.OpFALSE))
			require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, spender))
			require.False(t, n.stored(submitTDeclared, point).Found)
			n.rt.v3Eng.RegisterLookupService(submitTService, probe.LookupService)
		}
		reply := send()
		if subject == "abandon" {
			require.Equal(t, http.StatusOK, reply.Status, "%s", reply.Body)
			return errors.Join(
				faultCheckRule("ER8", "terminal delivery was not recorded", submitTAbandonCount(n, submitTDeclared) == 1),
				submitTDeclaredRestart(t, n, point, false),
			)
		}
		return submitTDeclaredReady(n)
	}
	t.Run("clean", func(t *testing.T) { require.NoError(t, run(t, false)) })
	return run(t, true)
}

func submitTRetain(t *testing.T, _ string) error {
	run := func(t *testing.T, disturb bool) error {
		n := submitTDeclaredNode(t, true)
		tx := submitTTx(t, 2100)
		point := identityTPoint(tx, 0)
		if disturb {
			probe := submitTObserveAdmission(t, n, submitTService, submitTDeclared, point)
			var reached bool
			probe.admit = func(context.Context, *engine.OutputAdmittedByTopic) error {
				reached = true
				return submitTCallbackError
			}
			_ = submitTSendHistorical(t, n, submitTDeclared, tx)
			require.True(t, reached, "did not fail the target's callback")
			require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTService), point, false, "ER1"))
			n.rt.v3Eng.RegisterLookupService(submitTService, probe.LookupService)
		} else {
			require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, tx))
		}
		require.True(t, n.stored(submitTDeclared, point).Found)
		child := submitTSpend(tx, submitTOutput(1000, script.OpTRUE))
		require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, child))
		parent := n.stored(submitTDeclared, point)
		require.True(t, parent.Found && parent.Spent, "retain fixture lost its spent parent")
		if disturb {
			require.NoError(t, submitTHasOutput(t, submitTReadOrdinary(n, submitTService), point, false, "ER1"))
			probe := submitTObserveAdmission(t, n, submitTService, submitTDeclared, point)
			var replayed int
			probe.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
				replayed++
				return probe.LookupService.OutputAdmittedByTopic(ctx, event)
			}
			require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTService), point, false, "ER1"))
			require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, tx))
			n.rt.v3Eng.RegisterLookupService(submitTService, probe.LookupService)
			return errors.Join(faultCheckRule("ER1", "resume did not deliver the retained admission exactly once", replayed == 1),
				submitTHasOutput(t, submitTRead(n, submitTService), point, true, "ER1"))
		}
		return submitTHasOutput(t, submitTRead(n, submitTService), point, true, "ER1")
	}
	t.Run("clean", func(t *testing.T) { require.NoError(t, run(t, false)) })
	return run(t, true)
}

func submitTSpendDuringResume(t *testing.T, _ string) error {
	tx := submitTTx(t, 2200)
	point := identityTPoint(tx, 0)
	spender := submitTSpend(tx, submitTOutput(1100, script.OpFALSE))
	t.Run("clean", func(t *testing.T) {
		n, probe := submitTNewFakeNode(t, point, 0, submitTX)
		require.NoError(t, submitTSendHistorical(t, n, submitTX, tx))
		require.NoError(t, submitTSendHistorical(t, n, submitTX, spender))
		require.False(t, n.stored(submitTX, point).Found)
		require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTFake), point, false, "ER2"))
		require.NoError(t, submitTDeletedReplay(t, n, probe, tx, point))
	})
	var result error
	for _, retained := range []bool{false, true} {
		result = errors.Join(result, submitTRaceSpend(t, tx, spender, point, retained))
	}
	return result
}

type submitTRetainingManager struct{ submitTManager }

func (m submitTRetainingManager) IdentifyAdmissibleOutputs(ctx context.Context, beef *transaction.Beef, id *chainhash.Hash, coins []uint32) (overlay.AdmittanceInstructions, error) {
	result, err := m.submitTManager.IdentifyAdmissibleOutputs(ctx, beef, id, coins)
	result.CoinsToRetain = coins
	return result, err
}

func submitTRaceSpend(t *testing.T, tx, spender *transaction.Transaction, point transaction.Outpoint, retained bool) error {
	t.Helper()
	n, lookup := submitTNewFakeNode(t, point, -1, submitTX)
	if retained {
		spender = submitTSpend(tx, submitTOutput(1100, script.OpTRUE))
		n.rt.v3Eng.RegisterTopicManager(submitTX, submitTRetainingManager{})
	}
	_ = submitTSendHistorical(t, n, submitTX, tx)
	require.Positive(t, lookup.callCount())
	require.True(t, n.stored(submitTX, point).Found)
	lookup.setFailures(0)
	callback := submitTObserveAdmission(t, n, submitTFake, submitTX, point)
	entered, released, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	callback.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		close(entered)
		if err := faultAwait(ctx, released); err != nil {
			return err
		}
		return callback.LookupService.OutputAdmittedByTopic(ctx, event)
	}
	release := sync.OnceFunc(func() { close(released) })
	defer func() {
		release()
		require.NoError(t, faultAwait(t.Context(), done))
	}()
	var resumeErr error
	go func() {
		defer close(done)
		resumeErr = submitTSendHistorical(t, n, submitTX, tx)
	}()
	wait, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-entered:
	case <-done:
		require.NoError(t, resumeErr)
		return faultCheckRule("ER5", "historical retry skipped the admission callback", false)
	case <-wait.Done():
		t.Fatal(wait.Err())
	}
	require.NoError(t, submitTSendHistorical(t, n, submitTX, spender))
	stored := n.stored(submitTX, point)
	require.Equal(t, retained, stored.Found)
	if retained {
		require.True(t, stored.Spent)
	}
	release()
	require.NoError(t, faultAwait(t.Context(), done))
	require.NoError(t, resumeErr)
	view := n.view(nil, []faultWatch{{submitTX, point}}, submitTX)
	// A lookup backed by BEEF can suppress a stale formula after deletion.
	// The probe's own lookup is also observed to distinguish that from cleanup.
	raw, err := lookup.Lookup(t.Context(), nil)
	require.NoError(t, err)
	if retained {
		lookup.mu.Lock()
		spends := lookup.spends[point]
		lookup.mu.Unlock()
		return errors.Join(
			faultCheckRule("ER2", "resume changed the stored spent output", view.Stored[0].Found && view.Stored[0].Spent),
			submitTHasOutput(t, submitTReadOrdinary(n, submitTFake), point, false, "ER2"),
			submitTHasOutput(t, submitTRead(n, submitTFake), point, false, "ER2"),
			faultCheckRule("ER5", "resume did not reissue the spend for the retained output", spends == 2),
			faultCheckRule("ER5", "retained spent output left a stale formula", !slices.ContainsFunc(raw.Formulas,
				func(formula sdklookup.LookupFormula) bool { return formula.Outpoint.Equal(&point) })),
		)
	}
	return errors.Join(
		submitTHasOutput(t, submitTRead(n, submitTFake), point, false, "ER2"),
		submitTDeletedReplay(t, n, lookup, tx, point),
		faultCheckRule("ER2", "the spent output was stored again", !view.Stored[0].Found),
		identityTExpectPage(view, "ER2"),
		faultCheckRule("ER5", "the non-retaining service kept a stale formula after the spend", len(raw.Formulas) == 0),
	)
}

func submitTDeletedReplay(t *testing.T, n *faultNode, probe *submitTLookup, tx *transaction.Transaction, point transaction.Outpoint) error {
	before := probe.callCount()
	var result error
	for _, path := range []struct{ route, name string }{{"/submit", "canonical"}, {"/overlay/submit", "legacy"}} {
		response := n.submitHTTP(path.route, tx, submitTX)
		result = errors.Join(result, faultCheckRule("ER2", path.route+" did not return the duplicate answer",
			submitTDuplicateHTTP(response.Status, string(response.Body), path.name)))
	}
	return errors.Join(result,
		submitTHistoricalDuplicates(t, n, tx),
		faultCheckRule("ER2", "duplicate delivered a resurrection callback", probe.callCount() == before),
		submitTHasOutput(t, submitTReadOrdinary(n, submitTFake), point, false, "ER2"))
}

func submitTPeriodic(t *testing.T, subject string) error {
	tx := submitTTx(t, 2300)
	point := identityTPoint(tx, 0)
	run := func(t *testing.T, failInitial bool) (*faultNode, *submitTLookup, *atomic.Bool) {
		submitTSetup(t)
		n := &faultNode{t: t, dir: t.TempDir(), beforeOverlay: func(rt *nodeRuntime) {
			cfg := rt.cfg
			cfg.Mesh.Closed = subject == "closed"
			if cfg.Mesh.Closed {
				cfg.Overlay.NamedPeers = []string{"http://127.0.0.1:1"}
			}
		}}
		n.start()
		n.rt.v3Eng.RegisterTopicManager(submitTX, submitTManager{})
		submitTMarkSynced(n, submitTX)
		lookup := submitTNewProbe(n, submitTFake, submitTX, point, 0)
		probe := submitTObserveAdmission(t, n, submitTFake, submitTX, point)
		var faulted atomic.Bool
		faulted.Store(failInitial)
		var calls atomic.Int32
		probe.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
			calls.Add(1)
			if faulted.Load() {
				return submitTCallbackError
			}
			return probe.LookupService.OutputAdmittedByTopic(ctx, event)
		}
		graph, root := submitTFallbackGraph(t, n, tx)
		err := graph.FinalizeGraph(t.Context(), root)
		if failInitial {
			require.Empty(t, lookup.formulas(), "the initial request must leave an unwritten callback")
		} else {
			require.NoError(t, err)
		}
		require.Positive(t, calls.Load(), "the GASP callback was never reached")
		require.True(t, n.stored(submitTX, point).Found)
		return n, lookup, &faulted
	}
	read := func(t *testing.T, n *faultNode) error {
		answers := submitTRead(n, submitTFake)
		return errors.Join(submitTHasOutput(t, answers, point, true, "ER4"),
			submitTClaims(answers, submitTReadReports(n), true))
	}
	t.Run("clean", func(t *testing.T) {
		n, _, _ := run(t, false)
		require.NoError(t, read(t, n))
	})
	n, lookup, faulted := run(t, true)
	require.NoError(t, submitTClaims(submitTRead(n, submitTFake), submitTReadReports(n), false))
	now := time.Unix(1_700_000_000, 0)
	v3engine.RetryOwedDue(t.Context(), n.rt.v3Eng, now)
	faulted.Store(false)
	v3engine.RetryOwedDue(t.Context(), n.rt.v3Eng, now.Add(30*time.Second))
	require.Empty(t, lookup.formulas(), "retry ran before its backoff expired")
	v3engine.RetryOwedDue(t.Context(), n.rt.v3Eng, now.Add(time.Minute))
	return read(t, n)
}
