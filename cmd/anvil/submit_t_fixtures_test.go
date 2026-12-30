package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/BSVanon/Anvil/internal/overlay/lookupguard"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

const (
	submitTX        = "tm_submit_x"
	submitTY        = "tm_submit_y"
	submitTZ        = "tm_submit_z"
	submitTFake     = "ls_submit_probe"
	submitTDeclared = "tm_neutral"
	submitTService  = "ls_neutral"
	submitTWarning  = "index completion pending"
)

func submitTSetup(t *testing.T) {
	t.Helper()
	health.Default.Reset()
	t.Cleanup(health.Default.Reset)
}

func submitTNewProbe(n *faultNode, service, topic string, target transaction.Outpoint, failures int) *submitTLookup {
	probe := &submitTLookup{topic: topic, target: target, failures: failures, rows: make(map[transaction.Outpoint]struct{})}
	n.rt.v3Eng.RegisterLookupService(service, probe)
	n.rt.v3Handlers.TopicSync.ServiceTopics[service] = []string{topic}
	n.rt.legacyShim.ServiceTopics[service] = []string{topic}
	return probe
}

func submitTNewFakeNode(t *testing.T, target transaction.Outpoint, failures int, topics ...string) (*faultNode, *submitTLookup) {
	t.Helper()
	submitTSetup(t)
	n := newFaultNode(t, t.TempDir(), nil, false)
	for _, topic := range topics {
		n.rt.v3Eng.RegisterTopicManager(topic, submitTManager{})
	}
	submitTMarkSynced(n, topics...)
	return n, submitTNewProbe(n, submitTFake, topics[0], target, failures)
}

func submitTWithCallbackFault(t *testing.T, n *faultNode, probe *submitTLookup, tx *transaction.Transaction) {
	t.Helper()
	before := probe.callCount()
	_, err := n.submit(t.Context(), tx, []string{submitTX}, engine.SubmitModeHistorical, false, nil)
	if err != nil {
		require.Greater(t, probe.callCount(), before, "submit failed before its admission callback: %v", err)
	}
}

func submitTMarkSynced(n *faultNode, topics ...string) {
	n.rt.gaspTracker.MarkEnabled()
	for _, topic := range topics {
		n.rt.gaspTracker.RecordTopicSuccess(topic)
	}
	n.rt.gaspTracker.RecordSuccess()
}

func submitTTx(t *testing.T, amount uint64) *transaction.Transaction {
	t.Helper()
	return overlaytest.SpendingTx(t, submitTOutput(amount, script.OpTRUE))
}

func submitTSpend(parent *transaction.Transaction, out ...*transaction.TransactionOutput) *transaction.Transaction {
	child := transaction.NewTransaction()
	unlock := script.Script{}
	child.AddInputFromTx(parent, 0, nil)
	child.Inputs[0].UnlockingScript = &unlock
	for _, output := range out {
		child.AddOutput(output)
	}
	return child
}

func submitTDeclaration(t *testing.T, dir string, retain bool) {
	t.Helper()
	body := acceptanceDeclaration("51")
	if retain {
		body = strings.Replace(body, `"spent_inputs":"remove"`, `"spent_inputs":"retain"`, 1)
	}
	faultWriteDeclaration(t, dir, submitTDeclared, []byte(body))
}

var submitTRoutes = []string{"/lookup", "/overlay/query"}

func submitTRead(n *faultNode, service string) []faultResponse {
	n.t.Helper()
	return submitTReadQuery(n, faultQuery{service: service, body: json.RawMessage(`{}`)})
}

func submitTReadQuery(n *faultNode, query faultQuery) []faultResponse {
	n.t.Helper()
	body := faultLookupBody(n.t, query)
	var responses []faultResponse
	for _, route := range submitTRoutes {
		req := httptest.NewRequest(http.MethodPost, route, bytes.NewReader(body))
		req.Header.Set(lookupguard.WantCompleteHeader, "1")
		responses = append(responses, faultCaptureResponse(n.t, n.handler, req, route, nil, ""))
	}
	return responses
}

func submitTReadOrdinary(n *faultNode, service string) []faultResponse {
	query := faultQuery{service: service, body: json.RawMessage(`{}`)}
	var responses []faultResponse
	for _, route := range submitTRoutes {
		responses = append(responses, n.lookup(route, query))
	}
	return responses
}

type submitTReports struct {
	status, doctor []byte
}

func submitTReadReports(n *faultNode) submitTReports {
	n.t.Helper()
	read := func(path string, operator bool) []byte {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		if operator {
			req.Header.Set("X-Anvil-Auth", faultOperatorToken)
		}
		answer := faultCaptureResponse(n.t, n.handler, req, path, nil, "")
		require.Equal(n.t, http.StatusOK, answer.Status, "%s: %s", path, answer.Body)
		require.NotEmpty(n.t, answer.Body, "empty %s response", path)
		return answer.Body
	}
	return submitTReports{status: read("/status", false), doctor: read("/admin/doctor", true)}
}

func submitTClaims(answers []faultResponse, reports submitTReports, complete bool) error {
	var violations error
	for i, answer := range answers {
		route := submitTRoutes[i]
		headers := []struct{ name, value string }{
			{lookupguard.CompleteHeader, answer.Complete},
			{gaspstatus.TopicSyncDoneHeader, answer.Readiness.Get(gaspstatus.TopicSyncDoneHeader)},
			{"X-Overlay-Gasp-Initial-Sync-Done", answer.Readiness.Get("X-Overlay-Gasp-Initial-Sync-Done")},
		}
		for _, h := range headers {
			ok := h.value == "true"
			if !complete {
				ok = h.value != "true"
			}
			violations = errors.Join(violations, faultCheckRule("ER3",
				fmt.Sprintf("%s %s = %q, complete=%t", route, h.name, h.value, complete), ok))
		}
	}
	for _, view := range []struct {
		path string
		body []byte
	}{{"/status", reports.status}, {"/admin/doctor", reports.doctor}} {
		violations = errors.Join(violations, faultCheckRule("ER3", fmt.Sprintf("%s completion warning, complete=%t", view.path, complete),
			bytes.Contains(view.body, []byte(submitTWarning)) != complete))
	}
	return violations
}

func submitTHasOutput(t *testing.T, answers []faultResponse, point transaction.Outpoint, present bool, rule string) error {
	t.Helper()
	var violations error
	for i, answer := range answers {
		route := submitTRoutes[i]
		if answer.Status != http.StatusOK {
			var refusal struct{ Code string }
			require.NoError(t, json.Unmarshal(answer.Body, &refusal))
			require.Equal(t, "lookup_incomplete", refusal.Code,
				"%s unexpected HTTP %d: %s", route, answer.Status, answer.Body)
			violations = errors.Join(violations, faultCheckRule(rule, route+" could not answer", !present))
			continue
		}
		var parsed struct{ Type string }
		require.NoError(t, json.Unmarshal(answer.Body, &parsed))
		require.Equal(t, "output-list", parsed.Type, route)
		points := identityTLookupPoints(t, route, answer)
		violations = errors.Join(violations, faultCheckRule(rule, fmt.Sprintf("%s output %s present=%t", route, point.String(), present),
			slices.Contains(points, point.String()) == present))
	}
	return violations
}
