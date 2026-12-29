package main

import (
	"context"
	"errors"
	"syscall"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/stretchr/testify/require"
)

func submitTClaimFault(t *testing.T, subject string) error {
	tx := submitTTx(t, 1800)
	point := identityTPoint(tx, 0)
	t.Run("clean", func(t *testing.T) {
		n, _ := submitTNewFakeNode(t, point, 0, submitTX)
		for range 2 {
			_, err := n.submit(t.Context(), tx, []string{submitTX}, engine.SubmitModeHistorical, false, nil)
			require.NoError(t, err)
			require.NoError(t, submitTClaims(submitTRead(n, submitTFake), submitTReadReports(n), true))
		}
	})
	if subject == "double-completion" {
		n, probe := submitTNewFakeNode(t, point, -1, submitTX)
		completed := submitTTx(t, 1801)
		_, err := n.submit(t.Context(), completed, []string{submitTX}, engine.SubmitModeHistorical, false, nil)
		require.NoError(t, err)
		submitTWithCallbackFault(t, n, probe, tx)
		require.Positive(t, probe.callCount(), "fault did not hit its admission callback")
		// Repeat the completion through the engine storage interface while a
		// different transaction is still owed in the same topic.
		pair := &overlay.AppliedTransaction{Topic: submitTX, Txid: completed.TxID()}
		require.NoError(t, n.rt.v3Eng.Storage.InsertAppliedTransaction(t.Context(), pair))
		require.True(t, n.stored(submitTX, point).Found)
		answers := submitTRead(n, submitTFake)
		require.NoError(t, submitTHasOutput(t, answers, identityTPoint(completed, 0), true, "ER1"))
		require.NoError(t, submitTHasOutput(t, answers, point, false, "ER1"))
		return submitTClaims(answers, submitTReadReports(n), false)
	}
	n, _ := submitTNewFakeNode(t, point, 0, submitTX)
	var diskErr error
	store := &faultStorageObserver{Storage: n.rt.anvilStore}
	n.rt.v3Eng.Storage = store
	if subject == "completion-write-fault" {
		store.finalize = func(ctx context.Context, pair *overlay.AppliedTransaction) error {
			if *pair.Txid != point.Txid || pair.Topic != submitTX {
				return store.Storage.InsertAppliedTransaction(ctx, pair)
			}
			n.journal.arm(faultFullDisk, 1, nil)
			defer n.journal.disarm()
			diskErr = store.Storage.InsertAppliedTransaction(ctx, pair)
			return diskErr
		}
	} else {
		n.journal.arm(faultFullDisk, 1, nil)
	}
	_, err := n.submit(t.Context(), tx, []string{submitTX}, engine.SubmitModeHistorical, false, nil)
	n.journal.disarm()
	if subject == "completion-write-fault" {
		require.ErrorIs(t, diskErr, syscall.ENOSPC, "final completion write did not hit the fault")
	} else {
		require.ErrorIs(t, err, syscall.ENOSPC, "first storage write did not hit the fault")
	}
	require.True(t, n.journal.hit, "no storage fault reached")
	if err != nil {
		require.True(t, errors.Is(err, syscall.ENOSPC), "unexpected submit failure: %v", err)
	}
	committed := subject == "completion-write-fault"
	require.Equal(t, committed, n.stored(submitTX, point).Found)
	return submitTClaims(submitTRead(n, submitTFake), submitTReadReports(n), !committed)
}
