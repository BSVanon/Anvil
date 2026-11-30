package spendwatch

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/bsv-blockchain/go-sdk/script/interpreter"
	"github.com/bsv-blockchain/go-sdk/script/interpreter/scriptflag"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// TransactionSource fetches a transaction by txid, so a candidate spend can
// be verified against the output it claims to spend. internal/certgate's
// own TransactionSource, and cmd/anvil's trackSource, already have this
// single method and so already satisfy this interface with no conversion.
type TransactionSource interface {
	Tx(context.Context, string) (*transaction.Transaction, error)
}

// ScriptVerifier returns a verifier confirming that spendingTxid really
// spends outpoint: it fetches both transactions, finds the input that names
// outpoint as its source, and executes that input's unlocking script
// against the referenced output's locking script. A nil error means the
// candidate is a genuine, script-valid spend.
//
// This is the check certificate revocation (internal/certgate) has always
// required before trusting a reported spend — moved here, not
// reimplemented, and its error texts kept, so Check and the poll loop
// (watch.go) can require the exact same proof: every provider's "spent"
// answer passes through this (or whatever Verifier a Config supplies)
// before either one ever reports spent=true or dispatches a spend. A
// provider's unverifiable "spent" — a different transaction served under
// the claimed txid (the two hash checks below), no input naming the
// outpoint, a script that does not execute, or the claimed spend simply
// being unfetchable — is treated exactly like that provider being
// unreachable (see resolve, in providers.go).
func ScriptVerifier(source TransactionSource) Verifier {
	return func(ctx context.Context, outpoint, spendingTxid string) (int, error) {
		if source == nil {
			return -1, fmt.Errorf("transaction source is unavailable")
		}
		op, err := transaction.OutpointFromString(outpoint)
		if err != nil {
			return -1, fmt.Errorf("invalid revocation outpoint")
		}
		spend, err := source.Tx(ctx, spendingTxid)
		if err != nil || spend == nil || spend.TxID().String() != spendingTxid {
			return -1, fmt.Errorf("fetch candidate spend: %w", err)
		}
		inputIndex := -1
		for i, input := range spend.Inputs {
			if input.SourceTXID != nil && input.SourceTXID.String() == op.Txid.String() && input.SourceTxOutIndex == op.Index {
				inputIndex = i
				break
			}
		}
		if inputIndex < 0 {
			return -1, fmt.Errorf("candidate does not spend revocation outpoint")
		}
		sourceTx, err := source.Tx(ctx, op.Txid.String())
		if err != nil || sourceTx == nil || sourceTx.TxID().String() != op.Txid.String() {
			return -1, fmt.Errorf("fetch revocation transaction: %w", err)
		}
		if int(op.Index) >= len(sourceTx.Outputs) || sourceTx.Outputs[op.Index].LockingScript == nil {
			return -1, fmt.Errorf("revocation output is missing")
		}
		vctx, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if err := interpreter.NewEngine().Execute(
			interpreter.WithTx(spend, inputIndex, sourceTx.Outputs[op.Index]),
			interpreter.WithFlags(scriptflag.MainNetActivationHeights.BlockValidationFlags(math.MaxUint32, math.MaxUint32)),
			interpreter.WithContext(vctx),
		); err != nil {
			return -1, fmt.Errorf("candidate spend script failed: %w", err)
		}
		return inputIndex, nil
	}
}
