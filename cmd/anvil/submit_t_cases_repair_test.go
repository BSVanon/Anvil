package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func submitTDoctorRepair(t *testing.T, n *faultNode) string {
	t.Helper()
	server := httptest.NewServer(n.handler)
	defer server.Close()
	n.rt.cfg.API.AuthToken = faultOperatorToken
	output := captureStdout(t, func() {
		doctorOverlayCompletionStep(doctorOptions{yes: true}, n.rt.cfg, server.URL)
	})
	require.Contains(t, output, "Retrying overlay index completion")
	require.NotContains(t, output, "repair unavailable")
	return output
}

func submitTRepair(t *testing.T, subject string) error {
	if subject == "abandoned-re-index" {
		return submitTAbandonedReindex(t)
	}
	for _, phase := range []string{"recovers", "fails-again", "declared-failed"} {
		t.Run(phase, func(t *testing.T) {
			n := submitTDeclaredNode(t, false)
			if phase == "declared-failed" {
				submitTRepairFailedDeclared(t, n)
				return
			}
			tx := submitTTx(t, 1970)
			point := identityTPoint(tx, 0)
			probe := submitTObserveAdmission(t, n, submitTService, submitTDeclared, point)
			probe.admit = func(context.Context, *engine.OutputAdmittedByTopic) error { return submitTCallbackError }
			require.NotEqual(t, http.StatusOK, n.submitHTTP("/submit", tx, submitTDeclared).Status)
			require.Equal(t, 1, n.rt.anvilStore.OwedCount(submitTDeclared))
			attempts := 0
			probe.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
				attempts++
				if phase == "fails-again" {
					return submitTCallbackError
				}
				return probe.LookupService.OutputAdmittedByTopic(ctx, event)
			}
			output := submitTDoctorRepair(t, n)
			require.Equal(t, 1, attempts)
			require.Zero(t, n.rt.anvilStore.OwedCount(submitTDeclared))
			recovered := phase == "recovers"
			answers := submitTRead(n, submitTService)
			require.NoError(t, submitTHasOutput(t, answers, point, recovered, "ER4"))
			require.NoError(t, submitTClaims(answers, submitTReadReports(n), true))
			if recovered {
				require.Zero(t, submitTAbandonCount(n, submitTDeclared))
			} else {
				require.Contains(t, output, point.Txid.String())
				require.Equal(t, 1, submitTAbandonCount(n, submitTDeclared))
			}
		})
	}
	return nil
}

type submitTEmptyReindex struct{}

func (submitTEmptyReindex) Next(context.Context) (declaredlookup.ReindexItem, bool, error) {
	return declaredlookup.ReindexItem{}, false, nil
}

func submitTRepairFailedDeclared(t *testing.T, n *faultNode) {
	t.Helper()
	// Construct the real declared service with its boot callback visible to the
	// fixture so a canceled clear can put that same instance into failed state.
	var service *declaredlookup.LookupService
	eng, err := v3engine.New(&v3engine.Config{
		Storage: n.rt.anvilStore, LookupDB: n.rt.overlayDir.DB(), HeadersStore: n.rt.headerStore,
		DeclaredDir: filepath.Join(n.dir, "topics"), Logger: n.rt.logger,
		OnDeclaredLoad: func(_ []declared.Loaded, _ []declared.Refused, services map[string]*declaredlookup.LookupService, _ map[string]bool) {
			service = services[submitTService]
		},
	})
	require.NoError(t, err)
	require.NotNil(t, service)
	n.rt.v3Eng = eng
	indexed := submitTTx(t, 1971)
	beef, err := transaction.NewBeefFromTransaction(indexed)
	require.NoError(t, err)
	require.NoError(t, n.rt.anvilStore.InsertOutputs(t.Context(), submitTDeclared, indexed.TxID(), []uint32{0}, nil, beef, nil))
	atomicBEEF, err := beef.AtomicBytes(indexed.TxID())
	require.NoError(t, err)
	require.NoError(t, service.OutputAdmittedByTopic(t.Context(), &engine.OutputAdmittedByTopic{Topic: submitTDeclared, AtomicBEEF: atomicBEEF}))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, service.Reindex(ctx, submitTEmptyReindex{}), context.Canceled)
	probe := submitTObserveAdmission(t, n, submitTService, submitTDeclared, identityTPoint(indexed, 0))
	attempts := 0
	probe.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		attempts++
		return probe.LookupService.OutputAdmittedByTopic(ctx, event)
	}
	submitTDoctorRepair(t, n)
	require.Equal(t, 1, attempts)
	require.Equal(t, 1, n.rt.anvilStore.OwedCount(submitTDeclared))
	require.Zero(t, submitTAbandonCount(n, submitTDeclared))
}

func submitTAbandonedReindex(t *testing.T) error {
	n := submitTDeclaredNode(t, false)
	tx := submitTTx(t, 1975)
	point := identityTPoint(tx, 0)
	broken := submitTObserveAdmission(t, n, submitTService, submitTDeclared, point)
	broken.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		payload := *event
		payload.AtomicBEEF = nil
		return broken.LookupService.OutputAdmittedByTopic(ctx, &payload)
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	require.NoError(t, n.rt.anvilStore.InsertOutputs(t.Context(), submitTDeclared, tx.TxID(), []uint32{0}, nil, beef, nil))
	require.Contains(t, submitTDoctorRepair(t, n), point.Txid.String())
	require.Equal(t, 1, submitTAbandonCount(n, submitTDeclared))
	n.restart()
	submitTMarkSynced(n, submitTDeclared)
	require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTService), point, false, "ER4"))
	require.NoError(t, submitTAbandonmentReports(t, submitTReadReports(n), submitTDeclared, point))
	fixed := submitTObserveAdmission(t, n, submitTService, submitTDeclared, point)
	attempts := 0
	fixed.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		attempts++
		return fixed.LookupService.OutputAdmittedByTopic(ctx, event)
	}
	for range 2 {
		require.NotContains(t, submitTDoctorRepair(t, n), point.Txid.String())
		require.Equal(t, 1, attempts)
		require.Equal(t, 1, submitTAbandonCount(n, submitTDeclared))
		reports := submitTReadReports(n)
		require.NoError(t, submitTClaims(submitTRead(n, submitTService), reports, true))
		require.NotContains(t, string(reports.status), "index completion work was abandoned")
		var report struct{ Results []doctor.Result }
		require.NoError(t, json.Unmarshal(reports.doctor, &report))
		cleared := 0
		for _, result := range report.Results {
			if result.ID == doctor.IndexCompletionAbandonedID || result.ID == "overlay.declared_reindex" {
				require.Equal(t, doctor.StatusOK, result.Status)
				cleared++
			}
		}
		require.Equal(t, 2, cleared)
	}
	return submitTHasOutput(t, submitTRead(n, submitTService), point, true, "ER4")
}
