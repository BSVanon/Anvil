package main

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func submitTCallback(t *testing.T, subject string) error {
	tx := submitTTx(t, 1300)
	point := identityTPoint(tx, 0)
	failureCount := 1
	if subject == "persistent" {
		failureCount = -1
	}
	t.Run("clean", func(t *testing.T) {
		n := submitTDeclaredNode(t, false)
		require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, tx))
		answers := submitTRead(n, submitTService)
		require.NoError(t, submitTHasOutput(t, answers, point, true, "ER1"))
		require.NoError(t, submitTClaims(answers, submitTReadReports(n), true))
	})
	n := submitTDeclaredNode(t, false)
	probe := submitTObserveAdmission(t, n, submitTService, submitTDeclared, point)
	calls := 0
	probe.admit = func(ctx context.Context, event *engine.OutputAdmittedByTopic) error {
		calls++
		if failureCount != 0 {
			if failureCount > 0 {
				failureCount--
			}
			return submitTCallbackError
		}
		return probe.LookupService.OutputAdmittedByTopic(ctx, event)
	}
	_ = submitTSendHistorical(t, n, submitTDeclared, tx)
	require.Positive(t, calls, "fault did not hit its admission callback")
	require.True(t, n.stored(submitTDeclared, point).Found, "fault occurred before the output batch")
	answers := submitTRead(n, submitTService)
	var result error
	incomplete := submitTHasOutput(t, answers, point, true, "ER1")
	if incomplete != nil {
		result = submitTClaims(answers, submitTReadReports(n), false)
	}
	if subject == "once" {
		result = errors.Join(result, incomplete, submitTClaims(answers, submitTReadReports(n), true))
	}
	if subject == "persistent" {
		beforeRetry := calls
		_ = submitTSendHistorical(t, n, submitTDeclared, tx)
		require.Greater(t, calls, beforeRetry, "retry must reach the still-failing callback")
		answers = submitTRead(n, submitTService)
		require.NoError(t, submitTHasOutput(t, answers, point, false, "ER1"))
		result = errors.Join(result, submitTClaims(answers, submitTReadReports(n), false))
		failureCount = 0
	}
	require.NoError(t, submitTSendHistorical(t, n, submitTDeclared, tx))
	rule := "ER1"
	if subject == "persistent" {
		rule = "ER4"
	}
	assertSettled := func() error {
		answers := submitTRead(n, submitTService)
		return errors.Join(submitTHasOutput(t, answers, point, true, rule), submitTClaims(answers, submitTReadReports(n), true))
	}
	result = errors.Join(result, assertSettled())
	n.restart()
	submitTMarkSynced(n, submitTDeclared)
	return errors.Join(result, assertSettled())
}

func submitTNoResurrection(t *testing.T, _ string) error {
	tx := submitTTx(t, 1400)
	point := identityTPoint(tx, 0)
	spend := submitTSpend(tx, submitTOutput(1000, script.OpFALSE))
	run := func(t *testing.T, failures int) error {
		n, probe := submitTNewFakeNode(t, point, failures, submitTX)
		send := func() error {
			t.Helper()
			_, err := n.submit(t.Context(), tx, []string{submitTX}, engine.SubmitModeHistorical, false, nil)
			return err
		}
		if failures == 0 {
			require.NoError(t, send())
		} else {
			submitTWithCallbackFault(t, n, probe, tx)
		}
		require.Positive(t, probe.callCount())
		require.True(t, n.stored(submitTX, point).Found)
		require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTFake), point, failures == 0, "ER2"))
		_, err := n.submit(t.Context(), spend, []string{submitTX}, engine.SubmitModeHistorical, false, nil)
		require.NoError(t, err)
		require.False(t, n.stored(submitTX, point).Found, "spend must evict the fixture output")
		probe.setFailures(0)
		before := probe.callCount()
		canonical := n.submitHTTP("/submit", tx, submitTX)
		legacy := n.submitHTTP("/overlay/submit", tx, submitTX)
		boundaries := submitTHistoricalDuplicates(t, n, tx)
		view := n.view(nil, []faultWatch{{submitTX, point}}, submitTX)
		return errors.Join(
			faultCheckRule("ER2", "replay recreated a deleted output in storage", !view.Stored[0].Found),
			faultCheckRule("ER2", "canonical replay did not return duplicate STEAK", submitTDuplicateHTTP(canonical.Status, string(canonical.Body), "canonical")),
			faultCheckRule("ER2", "legacy replay did not return a 200 duplicate after canonical completion",
				legacy.Status == http.StatusOK && submitTDuplicateHTTP(legacy.Status, string(legacy.Body), "legacy")),
			boundaries,
			faultCheckRule("ER2", "replay notified the deleted output", probe.callCount() == before),
			submitTHasOutput(t, submitTReadOrdinary(n, submitTFake), point, false, "ER2"),
			submitTHasOutput(t, submitTRead(n, submitTFake), point, false, "ER2"),
			identityTExpectPage(view, "ER2"),
		)
	}
	t.Run("clean", func(t *testing.T) { require.NoError(t, run(t, 0)) })
	return run(t, -1)
}

const submitTAckSecondService = "ls_submit_ack_other"

func submitTLegacyAck(t *testing.T, subject string) error {
	if subject == "legacy-retry" {
		return submitTLegacyRetry(t)
	}
	tx := submitTTx(t, 1500)
	point := identityTPoint(tx, 0)
	t.Run("clean", func(t *testing.T) {
		n, _ := submitTNewFakeNode(t, point, 0, submitTX, submitTY)
		submitTNewProbe(n, submitTAckSecondService, submitTY, point, 0)
		for range 2 {
			answer := n.submitHTTP("/overlay/submit", tx, submitTX, submitTY)
			require.Equal(t, http.StatusOK, answer.Status, "%s", answer.Body)
		}
		require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTFake), point, true, "ER7"))
		require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTAckSecondService), point, true, "ER7"))
	})
	var result error
	for _, faulted := range []string{submitTX, submitTY} {
		n, first := submitTNewFakeNode(t, point, 0, submitTX, submitTY)
		second := submitTNewProbe(n, submitTAckSecondService, submitTY, point, 0)
		probe, service := first, submitTFake
		if faulted == submitTY {
			probe, service = second, submitTAckSecondService
		}
		probe.setFailures(-1)
		initial := n.submitHTTP("/overlay/submit", tx, submitTX, submitTY)
		require.Positive(t, probe.callCount(), "legacy route did not hit the callback fault")
		require.True(t, n.stored(faulted, point).Found)
		owed := n.submitHTTP("/overlay/submit", tx, submitTX, submitTY)
		single := n.submitHTTP("/overlay/submit", tx, faulted)
		require.NoError(t, submitTHasOutput(t, submitTRead(n, service), point, false, "ER7"))
		for _, answer := range []faultResponse{initial, owed, single} {
			result = errors.Join(result, faultCheckRule("ER7", "owed legacy submit did not return a coded retryable 503",
				answer.Status == http.StatusServiceUnavailable && answer.RetryAfter != "" &&
					strings.Contains(string(answer.Body), `"code":"index_completion_pending"`)))
		}

	}
	return result
}

func submitTLegacyRetry(t *testing.T) error {
	tx := submitTTx(t, 1500)
	point := identityTPoint(tx, 0)
	n, probe := submitTNewFakeNode(t, point, -1, submitTX, submitTY)
	submitTNewProbe(n, submitTAckSecondService, submitTY, point, 0)
	_ = n.submitHTTP("/overlay/submit", tx, submitTX, submitTY)
	require.Positive(t, probe.callCount(), "legacy route did not hit the callback fault")
	require.True(t, n.stored(submitTX, point).Found)
	_ = n.submitHTTP("/overlay/submit", tx, submitTX, submitTY)
	require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTFake), point, false, "ER7"))

	probe.setFailures(0)
	finished := n.submitHTTP("/overlay/submit", tx, submitTX, submitTY)
	return errors.Join(
		faultCheckRule("ER7", "legacy retry failed after the callback recovered", finished.Status == http.StatusOK),
		submitTHasOutput(t, submitTRead(n, submitTFake), point, true, "ER7"),
		submitTHasOutput(t, submitTRead(n, submitTAckSecondService), point, true, "ER7"),
	)
}

func submitTHistoricalDuplicates(t *testing.T, n *faultNode, tx *transaction.Transaction) error {
	t.Helper()
	var result error
	for _, path := range []string{"recorded-gasp", "explicit-advertisement"} {
		answer := submitTPath(t, n, tx, path)()
		result = errors.Join(result, faultCheckRule("ER2", path+" did not accept the duplicate", answer.err == nil))
	}
	return result
}

func submitTEarlySpendFence(t *testing.T) error {
	parent := submitTTx(t, 1701)
	parentPoint := identityTPoint(parent, 0)
	tx := submitTSpend(parent, submitTOutput(1000, script.OpTRUE))
	n, _ := submitTNewFakeNode(t, identityTPoint(tx, 0), 0, submitTX, submitTY)
	require.NoError(t, submitTSendHistorical(t, n, submitTX, tx))
	store := n.rt.anvilStore
	zero := store.MarkUTXOsAsSpent(t.Context(), nil, submitTX, tx.TxID())
	_, err := n.submit(t.Context(), parent, []string{submitTX, submitTY}, engine.SubmitModeHistorical, false, nil)
	require.NoError(t, err)
	mixed := store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{&parentPoint}, submitTX, tx.TxID())
	require.NoError(t, store.MarkUTXOsAsSpent(t.Context(), []*transaction.Outpoint{&parentPoint}, submitTY, tx.TxID()))
	x, y := n.stored(submitTX, parentPoint), n.stored(submitTY, parentPoint)
	return errors.Join(
		faultCheckRule("ER6", "empty spend passed an applied fence", zero != nil && zero.Error() == "applied_in_flight"),
		faultCheckRule("ER6", "an applied topic marked an admitted input spent", mixed != nil && mixed.Error() == "applied_in_flight" && x.Found && !x.Spent),
		faultCheckRule("ER6", "a different unapplied topic could not mark its input spent", y.Found && y.Spent))
}
