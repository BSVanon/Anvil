package main

import (
	"fmt"
	"slices"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/stretchr/testify/require"
)

const submitTSidecarNotice faultStep = "sidecar admission notice"

func init() {
	registerFaultChildOperation("trace-admission-notice", func(t *testing.T, n *faultNode, a faultProcessAttempt, _ *faultStepTransport) faultProcessResult {
		n.rt.anvilStore.SetSidecarEvents(func(topic string, _ fmt.Stringer, vouts []uint32) {
			if topic == submitTDeclared && slices.Contains(vouts, uint32(0)) {
				_ = n.journal.step(submitTSidecarNotice)
			}
		})
		return faultSubmitInChild(t, n, a)
	})
}

func submitTFences(t *testing.T, subject string) error {
	submitTSetup(t)
	dir := t.TempDir()
	submitTDeclaration(t, dir, false)
	parent := submitTTx(t, 2500)
	parentPoint := identityTPoint(parent, 0)
	tx := parent
	if subject == "pure-removal" {
		n := newFaultNode(t, dir, nil, true)
		require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, parent))
		require.True(t, n.stored(submitTDeclared, parentPoint).Found)
		n.close()
		tx = submitTSpend(parent, submitTOutput(1000, script.OpFALSE))
	}
	point := identityTPoint(tx, 0)
	attempt := faultProcessFixture(t, tx, []string{submitTDeclared})
	attempt.Operation = "trace-admission-notice"
	cleanDir := faultCloneDir(t, dir)
	clean := attempt.run(t, cleanDir, faultNoFault, 0, nil)

	if subject == "sidecar-notice" {
		noticeAt := slices.Index(clean.Steps, submitTSidecarNotice)
		require.Greater(t, noticeAt, 0, "uncut admission must emit a notice")
		writeAt := -1
		for i, step := range slices.Backward(clean.Steps[:noticeAt]) {
			if step == faultAfterWrite {
				writeAt = i
				break
			}
		}
		require.NotEqual(t, -1, writeAt)
		cutDir := faultCloneDir(t, dir)
		cut := attempt.run(t, cutDir, faultStop, writeAt+1, clean.Steps)
		require.NotContains(t, cut.Steps, submitTSidecarNotice)
		store, closeStore := faultInterruptedStore(t, cutDir)
		require.True(t, faultReadStored(t, store, submitTDeclared, point).Found, "the notice cut must be after the output batch")
		closeStore()
		replay := attempt.run(t, cutDir, faultNoFault, 0, nil)
		require.NotContains(t, replay.Steps, submitTSidecarNotice, "a replay does not recover the cut notice")
		return nil
	}

	remove := func(dir string) (parent, spender faultStored, hasBEEF bool) {
		t.Helper()
		store, closeStore := faultInterruptedStore(t, dir)
		defer closeStore()
		err := store.LoadAncillaryBeef(t.Context(), &engine.Output{Topic: submitTDeclared, Outpoint: point})
		if err != nil {
			require.ErrorIs(t, err, engine.ErrNotFound)
		}
		return faultReadStored(t, store, submitTDeclared, parentPoint), faultReadStored(t, store, submitTDeclared, point), err == nil
	}
	cleanParent, cleanSpender, cleanBEEF := remove(cleanDir)
	require.False(t, cleanParent.Found)
	require.True(t, cleanSpender.Applied && cleanBEEF)
	for i, step := range clean.Steps {
		if step != faultBeforeWrite {
			continue
		}
		cutDir := faultCloneDir(t, dir)
		attempt.run(t, cutDir, faultStop, i+1, clean.Steps)
		cutParent, cutSpender, cutBEEF := remove(cutDir)
		if cutParent.Found || cutSpender.Applied || cutBEEF {
			continue
		}
		n := newFaultNode(t, cutDir, nil, true)
		steak, err := n.submit(t.Context(), tx, []string{submitTDeclared}, attempt.Mode, false, nil)
		require.NoError(t, err)
		entry := steak[submitTDeclared]
		if entry != nil {
			require.Empty(t, entry.CoinsRemoved)
			require.Empty(t, entry.OutputsToAdmit)
		}
		require.False(t, n.stored(submitTDeclared, parentPoint).Found)
		require.NoError(t, identityTExpectPage(n.view(nil, nil, submitTDeclared), "ER2"))
		require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTService), parentPoint, false, "ER2"))
		return nil
	}
	t.Fatal("no journal cut between the pure removal and its applied write")
	return nil
}
