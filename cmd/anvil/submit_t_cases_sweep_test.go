package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/gaspstatus"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/stretchr/testify/require"
)

type submitTSweepState struct {
	outputs  []faultStored
	parent   faultStored
	declared []faultResponse
	builtin  []faultResponse
	reports  submitTReports
}

type submitTSweepObservation struct {
	persisted           []faultStored
	restarted, replayed submitTSweepState
	retry               faultResponse
}

func submitTWriteCuts(t *testing.T, _ string) error {
	submitTSetup(t)
	dir := t.TempDir()
	submitTDeclaration(t, dir, true)
	parent := submitTTx(t, 4000)
	parentPoint := identityTPoint(parent, 0)
	cert := newIdentityTFixture(t)
	payload, err := json.Marshal(cert.certificate(t, 51, true))
	require.NoError(t, err)
	tx := submitTSpend(parent, submitTOutput(1000, script.OpTRUE), cert.output(t, payload))
	declaredPoint, builtinPoint := identityTPoint(tx, 0), identityTPoint(tx, 1)
	network := newFaultNetwork(t)
	node := newFaultNode(t, dir, network, true)
	parentAnswer := node.submitHTTP("/submit", parent, submitTDeclared)
	require.Equal(t, http.StatusOK, parentAnswer.Status, "%s", parentAnswer.Body)
	require.True(t, node.stored(submitTDeclared, parentPoint).Found)
	node.close()

	topics := []string{submitTDeclared, identityTTopic}
	attempt := faultProcessFixture(t, tx, topics)
	attempt.Route = "/submit"
	attempt.ARC = network.arcURL
	watches := []faultWatch{{submitTDeclared, declaredPoint}, {identityTTopic, builtinPoint}}
	observe := func(n *faultNode) submitTSweepState {
		return submitTSweepState{
			outputs:  n.view(nil, watches).Stored,
			parent:   n.stored(submitTDeclared, parentPoint),
			declared: submitTRead(n, submitTService),
			builtin:  submitTReadQuery(n, identityTByPoint(t, builtinPoint)),
			reports:  submitTReadReports(n),
		}
	}
	check := func(t *testing.T, state submitTSweepState, replayed bool) error {
		t.Helper()
		declared, builtin := state.outputs[0], state.outputs[1]
		result := faultCheckRule("ER1", "retained parent disappeared", state.parent.Found)
		if replayed {
			result = errors.Join(result, faultCheckRule("ER1", "resubmit did not publish both live outputs",
				declared.Found && !declared.Spent && builtin.Found && !builtin.Spent))
		}
		result = errors.Join(result,
			submitTHasOutput(t, state.declared, declaredPoint, declared.Found && !declared.Spent, "ER1"),
			submitTClaims(state.declared, state.reports, true),
		)
		for _, answer := range state.builtin {
			result = errors.Join(result,
				faultCheckRule("ER3", "identity lookup advertised unsupported completeness", answer.Complete == "false"),
				faultCheckRule("ER3", "identity GASP readiness did not settle",
					answer.Readiness.Get(gaspstatus.TopicSyncDoneHeader) == "true" &&
						answer.Readiness.Get("X-Overlay-Gasp-Initial-Sync-Done") == "true"))
		}
		if declared.Found && !declared.Spent {
			result = errors.Join(result, faultCheckRule("ER1", "retained parent is missing its child's ConsumedBy link",
				slices.Equal(state.parent.ConsumedBy, []string{declaredPoint.String()})))
		}
		wantBuiltin := []string{}
		if builtin.Found && !builtin.Spent {
			wantBuiltin = append(wantBuiltin, builtinPoint.String())
		}
		return errors.Join(result, identityTExpectLookup(t, faultView{Lookup: state.builtin}, 1, "ER1", wantBuiltin...))
	}
	return faultSweep(t, faultSweepPlan[submitTSweepObservation]{
		SeedDir: dir, Attempt: attempt, Kind: faultStop,
		Observe: func(t *testing.T, dir string) submitTSweepObservation {
			store, closeStore := faultInterruptedStore(t, dir)
			var persisted []faultStored
			for _, watch := range watches {
				persisted = append(persisted, faultReadStored(t, store, watch.topic, watch.point))
			}
			closeStore()
			n := newFaultNode(t, dir, network, true)
			defer n.close()
			submitTMarkSynced(n, topics...)
			before := observe(n)
			reply := n.submitHTTP("/submit", tx, topics...)
			return submitTSweepObservation{persisted, before, observe(n), reply}
		},
		CheckClean: func(t *testing.T, result faultProcessResult, before, clean submitTSweepObservation) {
			require.Equal(t, http.StatusOK, result.Status)
			require.Contains(t, result.Steps, faultBeforeWrite)
			require.Contains(t, result.Steps, faultAfterWrite)
			require.False(t, before.restarted.outputs[0].Found)
			require.False(t, before.restarted.outputs[1].Found)
			require.NoError(t, check(t, clean.restarted, true))
			require.Equal(t, http.StatusOK, clean.retry.Status)
			require.NoError(t, check(t, clean.replayed, true))
		},
		CheckCut: func(t *testing.T, replay faultReplay[submitTSweepObservation]) error {
			before := check(t, replay.Replayed.restarted, false)
			for i, durable := range replay.Replayed.persisted {
				if durable.Found && !durable.Spent {
					reopened := replay.Replayed.restarted.outputs[i]
					before = errors.Join(before, faultCheckRule("ER1", "restart lost a durable live output in "+durable.Topic,
						reopened.Found && !reopened.Spent))
				}
			}
			after := check(t, replay.Replayed.replayed, true)
			retry := replay.Replayed.retry
			switch retry.Status {
			case http.StatusOK, http.StatusServiceUnavailable, http.StatusBadRequest, http.StatusInternalServerError:
			default:
				t.Fatalf("unexpected replay HTTP %d: %s", retry.Status, retry.Body)
			}
			after = errors.Join(after, faultCheckRule("ER1", "canonical resubmit did not succeed", retry.Status == http.StatusOK))
			if before != nil || after != nil {
				t.Logf("cut %d %s restart=%v resubmit=%v", replay.Cut, replay.Step, before, after)
			}
			return errors.Join(before, after)
		},
	})
}
