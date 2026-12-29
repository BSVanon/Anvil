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

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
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
	n.rt.v3Eng.RegisterLookupService(service, probe)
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
			observer, _ := submitTCountInserts(n, point)
			path := func() submitTRaceResult {
				answer := send()
				return submitTRaceResult{status: answer.Status, body: string(answer.Body)}
			}
			replies := submitTRace(t, observer, point, []string{submitTDeclared, submitTDeclared}, path, path)
			require.Equal(t, http.StatusOK, replies[0].status, "%+v", replies[0])
			require.True(t, n.stored(submitTDeclared, point).Found)
			return submitTDeclaredReady(n)
		}
		probe := submitTObserveAdmission(t, n, submitTService, submitTDeclared, point)
		var attempts int
		probe.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
			attempts++
			if attempts == 1 || subject == "skip-deleted" {
				return submitTCallbackError
			}
			bad := *event
			bad.OutputIndex = 100
			return probe.LookupService.OutputAdmittedByTopic(ctx, &bad)
		}
		_ = send()
		require.Positive(t, attempts)
		require.True(t, n.stored(submitTDeclared, point).Found)
		if subject == "skip-deleted" {
			spender := submitTSpend(tx, submitTOutput(1000, script.OpFALSE))
			require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, spender))
			require.False(t, n.stored(submitTDeclared, point).Found)
			n.rt.v3Eng.RegisterLookupService(submitTService, probe.LookupService)
		}
		_ = send()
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
			_ = submitTSendHistorical(t, n, submitTDeclared, tx)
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
		n, _ := submitTNewFakeNode(t, point, 0, submitTX)
		require.NoError(t, submitTSendHistorical(t, n, submitTX, tx))
		require.NoError(t, submitTSendHistorical(t, n, submitTX, spender))
		require.False(t, n.stored(submitTX, point).Found)
		require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTFake), point, false, "ER2"))
	})
	n, lookup := submitTNewFakeNode(t, point, -1, submitTX)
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
	require.NoError(t, faultAwait(t.Context(), entered))
	require.NoError(t, submitTSendHistorical(t, n, submitTX, spender))
	require.False(t, n.stored(submitTX, point).Found)
	release()
	require.NoError(t, faultAwait(t.Context(), done))
	require.NoError(t, resumeErr)
	view := n.view(nil, []faultWatch{{submitTX, point}}, submitTX)
	// A lookup backed by BEEF can suppress a stale formula after deletion.
	// The probe's own lookup is also observed to distinguish that from cleanup.
	raw, err := lookup.Lookup(t.Context(), nil)
	require.NoError(t, err)
	return errors.Join(
		submitTHasOutput(t, submitTRead(n, submitTFake), point, false, "ER2"),
		faultCheckRule("ER2", "the spent output was stored again", !view.Stored[0].Found),
		identityTExpectPage(view, "ER2"),
		faultCheckRule("ER5", "the non-retaining service kept a stale formula after the spend", len(raw.Formulas) == 0),
	)
}

func submitTPeriodic(t *testing.T, subject string) error {
	tx := submitTTx(t, 2300)
	point := identityTPoint(tx, 0)
	run := func(t *testing.T, failInitial bool) (*faultNode, *submitTLookup, <-chan struct{}) {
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
		lookup := submitTNewProbe(n, submitTFake, submitTX, point, 0)
		observed := make(chan struct{})
		probe := submitTObserveAdmission(t, n, submitTFake, submitTX, point)
		var calls atomic.Int32
		var faulted atomic.Bool
		faulted.Store(failInitial)
		notify := sync.OnceFunc(func() { close(observed) })
		probe.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
			calls.Add(1)
			if faulted.Load() {
				return submitTCallbackError
			}
			err := probe.LookupService.OutputAdmittedByTopic(ctx, event)
			if err == nil {
				notify()
			}
			return err
		}
		graph, root := submitTFallbackGraph(t, n, tx)
		err := graph.FinalizeGraph(t.Context(), root)
		if failInitial {
			require.Empty(t, lookup.formulas(), "the initial request must leave an unwritten callback")
			faulted.Store(false)
		} else {
			require.NoError(t, err)
		}
		require.Positive(t, calls.Load(), "the GASP callback was never reached")
		require.True(t, n.stored(submitTX, point).Found)
		return n, lookup, observed
	}
	read := func(n *faultNode, lookup *submitTLookup) error {
		if subject == "closed" {
			formulas := lookup.formulas()
			return faultCheckRule("ER4", "closed-mode lookup did not index the retried output",
				len(formulas) == 1 && formulas[0].Outpoint.Equal(&point))
		}
		return submitTHasOutput(t, submitTRead(n, submitTFake), point, true, "ER4")
	}
	t.Run("clean", func(t *testing.T) {
		n, lookup, admitted := run(t, false)
		require.NoError(t, faultAwait(t.Context(), admitted))
		require.NoError(t, read(n, lookup))
	})
	n, lookup, admitted := run(t, true)
	ctx, cancel := context.WithTimeout(t.Context(), 70*time.Second)
	defer cancel()
	select {
	case <-admitted:
		return read(n, lookup)
	case <-ctx.Done():
		return faultCheckRule("ER4", "periodic retry did not deliver the unwritten callback within one retry interval", false)
	}
}
