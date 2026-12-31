package topics

import (
	"context"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/stretchr/testify/require"
)

// cancelOnIdentityCheck cancels at a verification checkpoint without relying
// on how long a fixture takes to verify on the test machine.
type cancelOnIdentityCheck struct {
	context.Context
	cancel context.CancelFunc
	left   int
}

func (ctx *cancelOnIdentityCheck) Err() error {
	err := ctx.Context.Err()
	ctx.left--
	if ctx.left == 0 {
		ctx.cancel()
	}
	return err
}

func TestIdentityCheckTransientEarlyExits(t *testing.T) {
	for _, f := range identityCheckFixtures(t) {
		switch f.name {
		case "nine-identity-shapes", "non-pushdrop", "single-field", "oversized-field0",
			"65-pushdrop-fields", "not-json", "33-keyring-entries", "65-certificate-fields":
			t.Run(f.name, func(t *testing.T) {
				assertIdentityCheckInterrupted(t, f.tx, 0)
			})
		}
	}
	t.Run("nil-transaction", func(t *testing.T) {
		assertIdentityCheckInterrupted(t, nil, 0)
	})
	t.Run("missing-output", func(t *testing.T) {
		assertIdentityCheckInterrupted(t, new(transaction.Transaction), 0)
	})
}

func assertIdentityCheckInterrupted(t *testing.T, tx *transaction.Transaction, vout uint32) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checked, verdict := CheckIdentityOutput(&cancelOnIdentityCheck{ctx, cancel, 1}, tx, vout)
	require.Nil(t, checked)
	require.Equal(t, Verdict{Kind: Transient}, verdict)
}

func TestIdentityAdmitTransientOnLastOutput(t *testing.T) {
	tx := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}, Satoshis: 1})
	for name, checkpoint := range map[string]int{"after-loop-check": 2, "after-verdict-check": 3} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			result, err := NewIdentityTopicManager().AdmitContext(&cancelOnIdentityCheck{ctx, cancel, checkpoint}, tx.Bytes(), nil)
			require.Nil(t, result)
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestIdentityCheckTransientRealDeadline(t *testing.T) {
	publisher, _ := readPublishedIdentity(t)
	plain := &transaction.TransactionOutput{LockingScript: &script.Script{script.OpTRUE}}
	tx := &transaction.Transaction{Outputs: make([]*transaction.TransactionOutput, 400_009)}
	for i := range tx.Outputs[:400_000] {
		tx.Outputs[i] = plain
	}
	for i := range tx.Outputs[400_000:] {
		tx.Outputs[400_000+i] = publisher.Outputs[0]
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
	defer cancel()
	checked, verdict := CheckIdentityOutput(ctx, tx, 0)
	require.ErrorIs(t, ctx.Err(), context.DeadlineExceeded)
	require.Nil(t, checked)
	require.Equal(t, Verdict{Kind: Transient}, verdict)
}

func TestIdentityCheckTransient(t *testing.T) {
	tx, _ := readPublishedIdentity(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	checked, verdict := CheckIdentityOutput(&cancelOnIdentityCheck{ctx, cancel, 3}, tx, 0)
	require.Nil(t, checked)
	require.Equal(t, Verdict{Kind: Transient}, verdict)
	require.ErrorIs(t, ctx.Err(), context.Canceled)

	ctx, cancel = context.WithCancel(t.Context())
	defer cancel()
	// Admission checks its context before the loop and again at the output.
	result, err := NewIdentityTopicManager().AdmitContext(&cancelOnIdentityCheck{ctx, cancel, 4}, tx.Bytes(), nil)
	require.Nil(t, result)
	require.ErrorIs(t, err, context.Canceled)
}
