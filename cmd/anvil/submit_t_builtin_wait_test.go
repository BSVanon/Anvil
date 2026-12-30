package main

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubmitTBuiltinWaitScope(t *testing.T) {
	submitTSetup(t)
	enabled := []string{topics.UMPTopicName}
	dir := t.TempDir()
	submitTDeclaration(t, dir, false)
	n := &faultNode{t: t, dir: dir, net: newFaultNetwork(t), beforeOverlay: func(rt *nodeRuntime) {
		rt.cfg.Overlay.BuiltinTopics = enabled
	}}
	n.start()
	control := submitTTx(t, 1700)
	submitTMarkSynced(n, submitTDeclared, topics.UMPTopicName)
	success := n.submitHTTP("/overlay/submit", control, submitTDeclared)
	require.Equal(t, http.StatusOK, success.Status, "%s", success.Body)
	baselineAck := n.submitHTTP("/overlay/submit", control, submitTDeclared)
	require.Equal(t, http.StatusOK, baselineAck.Status)
	baseline := submitTRead(n, submitTService)
	baselineReports := submitTReadReports(n)
	require.True(t, submitTDoctorCurrent(t, baselineReports))

	tx := submitTTx(t, 1800)
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	store := n.rt.anvilStore
	// The wait must precede any decision about the stored output's payload.
	require.NoError(t, store.InsertOutputs(t.Context(), topics.UMPTopicName, tx.TxID(), []uint32{0}, nil, beef, nil))
	enabled = []string{}
	n.restart()
	submitTMarkSynced(n, submitTDeclared, topics.UMPTopicName)
	assert.Equal(t, "false", n.rt.v3Handlers.TopicSync.HeaderValue(topics.UMPLookupServiceName))
	assert.False(t, n.rt.anvilStore.BeginCompletionClaim(topics.UMPTopicName)())
	for i, answer := range submitTRead(n, submitTService) {
		require.Equal(t, http.StatusOK, answer.Status)
		require.Equal(t, "true", baseline[i].Complete)
		assert.Equal(t, "true", answer.Complete)
		for _, name := range []string{gaspstatus.TopicSyncDoneHeader, "X-Overlay-Gasp-Initial-Sync-Done"} {
			require.Equal(t, "true", baseline[i].Readiness.Get(name))
			assert.Equal(t, "true", answer.Readiness.Get(name))
		}
	}
	repeat := n.submitHTTP("/overlay/submit", control, submitTDeclared)
	assert.Equal(t, baselineAck.Status, repeat.Status)
	assert.JSONEq(t, string(baselineAck.Body), string(repeat.Body))

	reports := submitTReadReports(n)
	assert.True(t, submitTDoctorCurrent(t, reports))
	overlayHealth := func(body []byte) json.RawMessage {
		var status struct {
			OverlayHealth json.RawMessage `json:"overlay_health"`
		}
		require.NoError(t, json.Unmarshal(body, &status))
		require.NotEmpty(t, status.OverlayHealth)
		return status.OverlayHealth
	}
	assert.JSONEq(t, string(overlayHealth(baselineReports.status)), string(overlayHealth(reports.status)))
	var report doctor.Report
	require.NoError(t, json.Unmarshal(reports.doctor, &report))
	var pending doctor.Result
	for _, row := range report.Results {
		if row.ID == doctor.IndexCompletionPendingID {
			pending = row
		}
	}
	assert.Equal(t, doctor.StatusWarn, pending.Status)
	assert.Equal(t, float64(1), pending.Fields["count"])
	assert.Equal(t, "index completion pending while a built-in topic lookup is not enabled", pending.Summary)
	assert.Equal(t, doctor.Code("builtin_lookup_unavailable"), pending.Code)
	assert.NotContains(t, string(reports.doctor), tx.TxID().String())
	assert.NotContains(t, string(reports.status), tx.TxID().String())
	entries, err := n.rt.anvilStore.Abandonments()
	require.NoError(t, err)
	assert.Empty(t, entries)
	owed, err := n.rt.anvilStore.ReadOwed(storage.OwedPair{Topic: topics.UMPTopicName, Txid: *tx.TxID()})
	require.NoError(t, err)
	assert.NotNil(t, owed)
}
