package main

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

type submitTDeclaredBarrier struct {
	engine.TopicManager
	next atomic.Int32
	hold func(context.Context, int) error
}

func (m *submitTDeclaredBarrier) IdentifyAdmissibleOutputs(ctx context.Context, beef *transaction.Beef, txid *chainhash.Hash, previous []uint32) (overlay.AdmittanceInstructions, error) {
	i := m.next.Add(1) - 1
	if i < 2 {
		if err := m.hold(ctx, int(i)); err != nil {
			return overlay.AdmittanceInstructions{}, err
		}
	}
	return m.TopicManager.IdentifyAdmissibleOutputs(ctx, beef, txid, previous)
}

func submitTDeclaredRace(t *testing.T, n *faultNode, send func() faultResponse) {
	t.Helper()
	manager, ok := n.rt.v3Eng.GetTopicManager(submitTDeclared)
	require.True(t, ok)
	path := func() submitTRaceResult {
		reply := send()
		return submitTRaceResult{status: reply.Status, body: string(reply.Body)}
	}
	replies := submitTRaceHeld(t, func(hold func(context.Context, int) error) {
		n.rt.v3Eng.RegisterTopicManager(submitTDeclared, &submitTDeclaredBarrier{TopicManager: manager, hold: hold})
	}, path, path)
	for i, reply := range replies {
		require.Equal(t, http.StatusOK, reply.status, "submit %d: %s", i, reply.body)
	}
}

func submitTDeclaredRestart(t *testing.T, n *faultNode, point transaction.Outpoint, present bool) error {
	t.Helper()
	var result error
	for _, phase := range []string{"live", "restart"} {
		if phase == "restart" {
			n.restart()
			submitTMarkSynced(n, submitTDeclared)
		}
		answers := submitTRead(n, submitTService)
		result = errors.Join(result, submitTClaims(answers, submitTReadReports(n), true),
			submitTHasOutput(t, answers, point, present, "ER8"))
	}
	return result
}
