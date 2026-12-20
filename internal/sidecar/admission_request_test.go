package sidecar

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/limits"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

func TestAdmissionRequestWireAndMaximumWeight(t *testing.T) {
	const topic = "tm_\n<é😀"
	txid := strings.Repeat("ab", 32)
	beef := []byte{1, 2, 3, 4}
	for _, outputs := range [][]uint32{nil, {0, 1, math.MaxUint32}} {
		r := admissionRequest{topic, txid, outputs, beef}
		want, err := json.Marshal(struct {
			Topic   string   `json:"topic"`
			Txid    string   `json:"txid"`
			Outputs []uint32 `json:"outputs"`
			BEEF    []byte   `json:"beef"`
		}{topic, txid, append([]uint32{}, outputs...), beef})
		require.NoError(t, err)
		require.Equal(t, want, r.bytes())
	}
	maxAtomic := int(limits.MaxSubmitBody)
	require.LessOrEqual(t, admissionDecisionWeight(strings.Repeat("a", 50), maxAtomic/9, maxAtomic), AdmissionDecisionBytes)
}

func TestAdmissionDecisionBudgetDeadlineAndStructuralFailure(t *testing.T) {
	var calls, held atomic.Int64
	reg, _ := decisionRegistry(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.WriteString(w, `{"admit":[0]}`)
	})
	ctx := ObserveAdmissionBudget(t.Context(), func(delta int64) { held.Add(delta) })
	tx := overlaytest.FundingTx()
	beef, err := transaction.NewBeefFromTransaction(tx)
	require.NoError(t, err)
	require.NoError(t, admissionDecisions.Acquire(ctx, AdmissionDecisionBytes))
	short, cancel := context.WithTimeout(provenance.WithGASPSync(ctx), 20*time.Millisecond)
	_, err = reg.AdmitOutputs(short, "tm_example", beef, tx.TxID(), []uint32{0})
	cancel()
	admissionDecisions.Release(AdmissionDecisionBytes)
	require.ErrorIs(t, err, ErrFilterUnavailable)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, reg.AdmissionPaused("tm_example"))
	require.Zero(t, calls.Load())
	require.Zero(t, held.Load())

	bad := beef.Clone()
	bad.Transactions[*tx.TxID()].BumpIndex = len(bad.BUMPs)
	_, err = reg.AdmitOutputs(ctx, "tm_example", bad, tx.TxID(), []uint32{0})
	require.ErrorIs(t, err, engine.ErrInvalidTransaction)
	require.ErrorIs(t, err, ErrInvalidAdmissionBEEF)
	require.NotErrorIs(t, err, ErrAdmissionRequestTooLarge)
	require.Zero(t, calls.Load())
	require.Zero(t, held.Load())

	bad = beef.Clone()
	bad.Version = 0 // Fails inside SDK AtomicBytes after obtaining capacity.
	_, err = reg.AdmitOutputs(ctx, "tm_example", bad, tx.TxID(), []uint32{0})
	require.ErrorIs(t, err, ErrInvalidAdmissionBEEF)
	require.True(t, admissionDecisions.TryAcquire(AdmissionDecisionBytes))
	admissionDecisions.Release(AdmissionDecisionBytes)
	require.Zero(t, held.Load())
	require.Zero(t, calls.Load())

	outputs, err := reg.AdmitOutputs(ctx, "tm_example", beef, tx.TxID(), []uint32{0})
	require.NoError(t, err)
	require.Equal(t, []uint32{0}, outputs)
	require.EqualValues(t, 1, calls.Load())
	require.False(t, reg.AdmissionPaused("tm_example"))
	require.Zero(t, held.Load())

	panicCtx := ObserveAdmissionBudget(ctx, func(int64) { panic("observer panic") })
	require.Panics(t, func() { _, _ = reg.AdmitOutputs(panicCtx, "tm_example", beef, tx.TxID(), []uint32{0}) })
	require.True(t, admissionDecisions.TryAcquire(AdmissionDecisionBytes))
	admissionDecisions.Release(AdmissionDecisionBytes)
}
