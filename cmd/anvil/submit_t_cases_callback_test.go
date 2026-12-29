package main

import (
	"errors"
	"net/http"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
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
		n, _ := submitTNewFakeNode(t, point, 0, submitTX)
		_, err := n.submit(t.Context(), tx, []string{submitTX}, engine.SubmitModeHistorical, false, nil)
		require.NoError(t, err)
		answers := submitTRead(n, submitTFake)
		require.NoError(t, submitTHasOutput(t, answers, point, true, "ER1"))
		require.NoError(t, submitTClaims(answers, submitTReadReports(n), true))
	})
	n, probe := submitTNewFakeNode(t, point, failureCount, submitTX)
	send := func() {
		t.Helper()
		submitTWithCallbackFault(t, n, probe, tx)
	}
	send()
	require.Positive(t, probe.callCount(), "fault did not hit its admission callback")
	require.True(t, n.stored(submitTX, point).Found, "fault occurred before the output batch")
	answers := submitTRead(n, submitTFake)
	var result error
	incomplete := submitTHasOutput(t, answers, point, true, "ER1")
	if incomplete != nil {
		result = submitTClaims(answers, submitTReadReports(n), false)
	}
	if subject == "once" {
		result = errors.Join(result, incomplete)
	}
	if subject == "persistent" {
		send()
		answers = submitTRead(n, submitTFake)
		require.NoError(t, submitTHasOutput(t, answers, point, false, "ER1"))
		result = errors.Join(result, submitTClaims(answers, submitTReadReports(n), false))
		probe.setFailures(0)
	}
	send()
	answers = submitTRead(n, submitTFake)
	rule := "ER1"
	if subject == "persistent" {
		rule = "ER4"
	}
	return errors.Join(result, submitTHasOutput(t, answers, point, true, rule))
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
		require.NoError(t, send())
		view := n.view(nil, []faultWatch{{submitTX, point}}, submitTX)
		return errors.Join(
			faultCheckRule("ER2", "replay recreated a deleted output in storage", !view.Stored[0].Found),
			submitTHasOutput(t, submitTRead(n, submitTFake), point, false, "ER2"),
			identityTExpectPage(view, "ER2"),
		)
	}
	t.Run("clean", func(t *testing.T) { require.NoError(t, run(t, 0)) })
	return run(t, -1)
}

func submitTLegacyAck(t *testing.T, _ string) error {
	const secondService = "ls_submit_ack_other"
	tx := submitTTx(t, 1500)
	point := identityTPoint(tx, 0)
	t.Run("clean", func(t *testing.T) {
		n, _ := submitTNewFakeNode(t, point, 0, submitTX, submitTY)
		submitTNewProbe(n, secondService, submitTY, point, 0)
		for range 2 {
			answer := n.submitHTTP("/overlay/submit", tx, submitTX, submitTY)
			require.Equal(t, http.StatusOK, answer.Status, "%s", answer.Body)
		}
		require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTFake), point, true, "ER7"))
		require.NoError(t, submitTHasOutput(t, submitTRead(n, secondService), point, true, "ER7"))
	})
	n, probe := submitTNewFakeNode(t, point, -1, submitTX, submitTY)
	submitTNewProbe(n, secondService, submitTY, point, 0)
	initial := n.submitHTTP("/overlay/submit", tx, submitTX, submitTY)
	require.Positive(t, probe.callCount(), "legacy route did not hit the callback fault")
	require.True(t, n.stored(submitTX, point).Found)
	owed := n.submitHTTP("/overlay/submit", tx, submitTX, submitTY)
	require.NoError(t, submitTHasOutput(t, submitTRead(n, submitTFake), point, false, "ER7"))
	result := errors.Join(
		faultCheckRule("ER7", "initial legacy submit acknowledged while the callback fault was active", initial.Status != http.StatusOK),
		faultCheckRule("ER7", "legacy retry acknowledged while the fault still withheld the lookup output", owed.Status != http.StatusOK),
	)
	probe.setFailures(0)
	finished := n.submitHTTP("/overlay/submit", tx, submitTX, submitTY)
	return errors.Join(result,
		faultCheckRule("ER7", "legacy retry failed after the callback recovered", finished.Status == http.StatusOK),
		submitTHasOutput(t, submitTRead(n, submitTFake), point, true, "ER7"),
		submitTHasOutput(t, submitTRead(n, secondService), point, true, "ER7"),
	)
}
