package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"syscall"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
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
		reports := submitTReadReports(n)
		return errors.Join(submitTClaims(answers, reports, false),
			faultCheckRule("ER3", "repeated completion changed this topic's one outstanding record", submitTStatusPending(t, reports) == 1))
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

	committed := subject == "completion-write-fault"
	require.Equal(t, committed, n.stored(submitTX, point).Found)
	result := submitTClaims(submitTRead(n, submitTFake), submitTReadReports(n), !committed)
	if committed {
		result = errors.Join(result, submitTClaimAcrossWrite(t, false), submitTClaimAcrossWrite(t, true), submitTDeclaredDoctorPending(t))
		if store, ok := any(n.rt.anvilStore).(interface {
			HasOwed(string, *chainhash.Hash) (bool, error)
		}); ok {
			owed, err := store.HasOwed(submitTX, tx.TxID())
			require.NoError(t, err)
			result = errors.Join(result, faultCheckRule("ER3", "failed completion lost the owed record", owed))
		} else {
			result = errors.Join(result, faultCheckRule("ER3", "storage could not report completion debt", false))
		}
	}
	return result
}

func submitTClaimAcrossWrite(t *testing.T, failWrite bool) error {
	tx := submitTTx(t, 1802)
	n, probe := submitTNewFakeNode(t, identityTPoint(tx, 0), 0, submitTX)
	entered, released, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(released) })
	hold := sync.OnceFunc(func() { close(entered) })
	probe.selectHook = func(ctx context.Context) error {
		hold()
		return faultAwait(ctx, released)
	}
	defer func() {
		release()
		require.NoError(t, faultAwait(t.Context(), done))
	}()
	var answer faultResponse
	go func() {
		defer close(done)
		answer = submitTRead(n, submitTFake)[0]
	}()
	require.NoError(t, faultAwait(t.Context(), entered))
	if failWrite {
		n.journal.arm(faultFullDisk, 1, nil)
	}
	err := submitTSendHistorical(t, n, submitTX, tx)
	n.journal.disarm()
	if failWrite {
		require.ErrorIs(t, err, syscall.ENOSPC)
		require.True(t, n.journal.hit)
	} else {
		require.NoError(t, err)
	}
	release()
	require.NoError(t, faultAwait(t.Context(), done))
	require.Equal(t, http.StatusOK, answer.Status, "%s", answer.Body)
	return faultCheckRule("ER3", "a lookup selected before the write advertised current coverage after it",
		answer.Complete == "false" && answer.Readiness.Get(gaspstatus.TopicSyncDoneHeader) == "false" &&
			answer.Readiness.Get("X-Overlay-Gasp-Initial-Sync-Done") == "false")
}

func submitTDeclaredDoctorPending(t *testing.T) error {
	n := submitTDeclaredNode(t, false)
	// Establish a positive doctor claim before inducing a failed completion
	// on the same loaded declaration.
	require.True(t, submitTDoctorCurrent(t, submitTReadReports(n)))
	tx := submitTTx(t, 1803)
	atomic, err := tx.AtomicBEEF(false)
	require.NoError(t, err)
	beef, _, id, err := transaction.ParseBeef(atomic)
	require.NoError(t, err)
	store := n.rt.anvilStore
	// Apply the batch without a lookup failure. Debt alone must suppress
	// "current", even though the declaration was never marked dirty.
	require.NoError(t, store.InsertOutputs(t.Context(), submitTDeclared, id, []uint32{0}, nil, beef, nil))
	n.journal.arm(faultFullDisk, 1, nil)
	diskErr := store.InsertAppliedTransaction(t.Context(), &overlay.AppliedTransaction{Topic: submitTDeclared, Txid: id})
	n.journal.disarm()
	require.ErrorIs(t, diskErr, syscall.ENOSPC)
	reports := submitTReadReports(n)
	answers := submitTRead(n, submitTService)
	return faultCheckRule("ER3", "doctor or declared coverage reported current while the declaration was owed",
		answers[0].Complete != "true" && answers[1].Complete != "true" && !submitTDoctorCurrent(t, reports) && bytes.Contains(reports.doctor, []byte(submitTWarning)) &&
			submitTStatusPending(t, reports) == 1 && !bytes.Contains(reports.status, []byte(tx.TxID().String())) &&
			!bytes.Contains(reports.status, []byte(submitTDeclared)))
}

func submitTStatusPending(t *testing.T, reports submitTReports) int {
	t.Helper()
	var status struct {
		Health struct {
			Pending int `json:"index_completion_pending"`
		} `json:"overlay_health"`
	}
	require.NoError(t, json.Unmarshal(reports.status, &status))
	return status.Health.Pending
}

func submitTDoctorCurrent(t *testing.T, reports submitTReports) bool {
	t.Helper()
	var report doctor.Report
	require.NoError(t, json.Unmarshal(reports.doctor, &report))
	for _, result := range report.Results {
		if result.ID == "overlay.declared_reindex" && result.Status == doctor.StatusOK {
			return true
		}
	}
	return false
}
