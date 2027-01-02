package spendwatch

import (
	"context"
	"fmt"
	"math"
	"time"

	"github.com/BSVanon/Anvil/internal/chainnet"
	"github.com/bsv-blockchain/go-sdk/script/interpreter"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

const (
	maxConcurrentSpendVerifications = 4
	spendVerificationOverallTimeout = 30 * time.Second

	// UnminedTransactionHeight selects every currently active script rule.
	// An unmined transaction can only be mined under the current rules.
	UnminedTransactionHeight = math.MaxUint32
)

var spendVerificationTimeout = spendVerificationOverallTimeout

var spendVerificationSlots = make(chan struct{}, maxConcurrentSpendVerifications)

type spendVerificationDeadlineKey struct{}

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
func ScriptVerifier(source TransactionSource, chains ...chaintracker.ChainTracker) Verifier {
	var chain chaintracker.ChainTracker
	if len(chains) > 0 {
		chain = chains[0]
	}
	return func(ctx context.Context, outpoint, spendingTxid string) (int, error) {
		if spendVerificationWork.abandonedAtLimit() {
			spendVerificationWork.noteRefusal()
			return -1, errSpendVerificationWorkLimit
		}
		overallDeadline := time.Now().Add(spendVerificationTimeout)
		ctx = context.WithValue(ctx, spendVerificationDeadlineKey{}, overallDeadline)
		ctx, cancel := context.WithDeadline(ctx, overallDeadline)
		defer cancel()
		select {
		case spendVerificationSlots <- struct{}{}:
			defer func() { <-spendVerificationSlots }()
		case <-ctx.Done():
			return -1, ctx.Err()
		}
		if source == nil {
			return -1, fmt.Errorf("transaction source is unavailable")
		}
		source := source
		if bound, ok := source.(*chainBoundSource); ok {
			source = bound.forVerification()
			ctx = context.WithValue(ctx, walkCompletionKey{}, true)
		}
		op, err := transaction.OutpointFromString(outpoint)
		if err != nil {
			return -1, fmt.Errorf("invalid revocation outpoint")
		}
		spend, err := fetchVerificationTransaction(ctx, source, spendingTxid)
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
		sourceTx, err := fetchVerificationTransaction(ctx, source, op.Txid.String())
		if err != nil || sourceTx == nil || sourceTx.TxID().String() != op.Txid.String() {
			return -1, fmt.Errorf("fetch revocation transaction: %w", err)
		}
		if int(op.Index) >= len(sourceTx.Outputs) || sourceTx.Outputs[op.Index].LockingScript == nil {
			return -1, fmt.Errorf("revocation output is missing")
		}
		sourceHeight, err := scriptHeight(ctx, source, chain, op.Txid.String(), sourceTx)
		if err != nil {
			return -1, fmt.Errorf("establish revocation output height: %w", err)
		}
		spendHeight, err := scriptHeight(ctx, source, chain, spendingTxid, spend)
		if err != nil {
			return -1, fmt.Errorf("establish candidate spend height: %w", err)
		}
		if err := interpreter.NewEngine().Execute(
			interpreter.WithTx(spend, inputIndex, sourceTx.Outputs[op.Index]),
			interpreter.WithFlags(chainnet.Active().ScriptHeights.BlockValidationFlags(sourceHeight, spendHeight)),
			interpreter.WithContext(ctx),
		); err != nil {
			return -1, fmt.Errorf("candidate spend script failed: %w", err)
		}
		return inputIndex, nil
	}
}

func scriptHeight(ctx context.Context, source TransactionSource, chain chaintracker.ChainTracker, txid string, tx *transaction.Transaction) (uint32, error) {
	if heights, ok := source.(TransactionHeightSource); ok {
		return fetchVerificationHeight(ctx, heights, txid, tx)
	}
	if tx.MerklePath != nil {
		if chain == nil {
			return 0, fmt.Errorf("chain tracker is unavailable")
		}
		ok, err := tx.MerklePath.Verify(ctx, tx.TxID(), chain)
		if err != nil || !ok {
			return 0, fmt.Errorf("transaction merkle path is not proven by this node")
		}
		return tx.MerklePath.BlockHeight, nil
	}
	return 0, fmt.Errorf("transaction height is unknown")
}

type verificationTransactionResult struct {
	tx  *transaction.Transaction
	err error
}

// verificationPanic marks a recovered panic so callers can omit spend identifiers.
type verificationPanic string

func (p verificationPanic) Error() string { return string(p) }

func fetchVerificationTransaction(ctx context.Context, source TransactionSource, txid string) (*transaction.Transaction, error) {
	work, ok := spendVerificationWork.tryStart()
	if !ok {
		return nil, errSpendVerificationWorkLimit
	}
	done := make(chan verificationTransactionResult, 1)
	go func() {
		result := verificationTransactionResult{}
		defer func() {
			if p := recover(); p != nil {
				result.err = verificationPanic(fmt.Sprintf("transaction source panicked: %T", p))
			}
			work.complete()
			done <- result
		}()
		result.tx, result.err = source.Tx(ctx, txid)
	}()
	select {
	case result := <-done:
		return result.tx, result.err
	case <-verificationWaitCancellation(ctx):
		if work.abandon() {
			return nil, ctx.Err()
		}
		result := <-done
		return result.tx, result.err
	}
}

type verificationHeightResult struct {
	height uint32
	err    error
}

type verificationTransactionHeightResult struct {
	tx     *transaction.Transaction
	height uint32
	err    error
}

func fetchVerificationTransactionWithHeight(ctx context.Context, source TransactionWithHeightSource, txid string) (*transaction.Transaction, uint32, error) {
	work, ok := spendVerificationWork.tryStart()
	if !ok {
		return nil, 0, errSpendVerificationWorkLimit
	}
	done := make(chan verificationTransactionHeightResult, 1)
	go func() {
		result := verificationTransactionHeightResult{}
		defer func() {
			if p := recover(); p != nil {
				result.err = verificationPanic(fmt.Sprintf("transaction source panicked: %T", p))
			}
			work.complete()
			done <- result
		}()
		result.tx, result.height, result.err = source.TransactionWithHeight(ctx, txid)
	}()
	select {
	case result := <-done:
		return result.tx, result.height, result.err
	case <-verificationWaitCancellation(ctx):
		if work.abandon() {
			return nil, 0, ctx.Err()
		}
		result := <-done
		return result.tx, result.height, result.err
	}
}

func fetchVerificationHeight(ctx context.Context, source TransactionHeightSource, txid string, tx *transaction.Transaction) (uint32, error) {
	work, ok := spendVerificationWork.tryStart()
	if !ok {
		return 0, errSpendVerificationWorkLimit
	}
	done := make(chan verificationHeightResult, 1)
	go func() {
		result := verificationHeightResult{}
		defer func() {
			if p := recover(); p != nil {
				result.err = verificationPanic(fmt.Sprintf("transaction height source panicked: %T", p))
			}
			work.complete()
			done <- result
		}()
		result.height, result.err = source.TransactionHeight(ctx, txid, tx)
	}()
	select {
	case result := <-done:
		return result.height, result.err
	case <-verificationWaitCancellation(ctx):
		if work.abandon() {
			return 0, ctx.Err()
		}
		result := <-done
		return result.height, result.err
	}
}
