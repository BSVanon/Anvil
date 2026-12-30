package main

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/BSVanon/Anvil/internal/doctor"
	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSubmitTTopicReadinessScope(t *testing.T) {
	for _, owedTopic := range []string{submitTDeclared, topics.UMPTopicName} {
		t.Run(owedTopic, func(t *testing.T) {
			submitTSetup(t)
			dir := t.TempDir()
			submitTDeclaration(t, dir, false)
			n := &faultNode{t: t, dir: dir, journal: &faultJournal{}, beforeOverlay: func(rt *nodeRuntime) {
				rt.cfg.Overlay.BuiltinTopics = []string{topics.UMPTopicName}
			}}
			n.start()
			submitTMarkSynced(n, submitTDeclared, topics.UMPTopicName)

			tx := submitTTx(t, 1803)
			beef, err := transaction.NewBeefFromTransaction(tx)
			require.NoError(t, err)
			store := n.rt.anvilStore
			require.NoError(t, store.InsertOutputs(t.Context(), owedTopic, tx.TxID(), []uint32{0}, nil, beef, nil))
			n.journal.arm(faultFullDisk, 1, nil)
			diskErr := store.InsertAppliedTransaction(t.Context(), &overlay.AppliedTransaction{Topic: owedTopic, Txid: tx.TxID()})
			n.journal.disarm()
			require.ErrorIs(t, diskErr, syscall.ENOSPC)

			usersQuery, err := json.Marshal(topics.UMPLookupQuery{PresentationHash: strings.Repeat("32", 32)})
			require.NoError(t, err)
			for _, service := range []struct {
				topic string
				query faultQuery
			}{
				{submitTDeclared, faultQuery{service: submitTService, body: json.RawMessage(`{}`)}},
				{topics.UMPTopicName, faultQuery{service: topics.UMPLookupServiceName, body: usersQuery}},
			} {
				want := strconv.FormatBool(service.topic != owedTopic)
				for i, answer := range submitTReadQuery(n, service.query) {
					route := submitTRoutes[i]
					require.Equal(t, http.StatusOK, answer.Status, "%s %s: %s", route, service.query.service, answer.Body)
					for _, name := range []string{"X-Overlay-Gasp-Initial-Sync-Done", gaspstatus.TopicSyncDoneHeader} {
						assert.Equal(t, want, answer.Readiness.Get(name), "%s %s %s", route, service.query.service, name)
					}
					if service.topic == owedTopic {
						assert.NotEqual(t, "true", answer.Complete, "%s %s X-Overlay-Complete", route, service.query.service)
					}
				}
			}

			reports := submitTReadReports(n)
			assert.Equal(t, 1, submitTStatusPending(t, reports))
			var report doctor.Report
			require.NoError(t, json.Unmarshal(reports.doctor, &report))
			var pending doctor.Result
			for _, row := range report.Results {
				if row.ID == doctor.IndexCompletionPendingID {
					pending = row
				}
			}
			assert.Equal(t, doctor.StatusWarn, pending.Status)
			assert.Equal(t, submitTWarning, pending.Summary)
			assert.Equal(t, float64(1), pending.Fields["count"])
			for _, body := range [][]byte{reports.status, reports.doctor} {
				assert.NotContains(t, string(body), tx.TxID().String())
				assert.NotContains(t, string(body), submitTDeclared)
				assert.NotContains(t, string(body), topics.UMPTopicName)
			}
		})
	}
}
