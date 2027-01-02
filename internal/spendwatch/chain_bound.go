package spendwatch

import (
	"context"
	"errors"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

type walkCompletionKey struct{}

// verificationWaitCancellation lets the dependency see ctx's cancellation
// while keeping its caller waiting for the dependency's actual return.
func verificationWaitCancellation(ctx context.Context) <-chan struct{} {
	if ctx.Value(walkCompletionKey{}) != nil {
		return nil
	}
	return ctx.Done()
}

type chainBoundSource struct {
	fresh   TransactionWithHeightSource
	heights map[observedTransaction]uint32
}

type observedTransaction struct {
	txid string
	tx   *transaction.Transaction
}

// ChainBoundSource uses a fresh tracking source. ScriptVerifier gives it a
// private height memo for each verification, keyed by the transaction fetched.
func ChainBoundSource(source TransactionWithHeightSource) *chainBoundSource {
	return &chainBoundSource{fresh: source}
}

func (s *chainBoundSource) TransactionWithHeight(ctx context.Context, txid string) (*transaction.Transaction, uint32, error) {
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	if s.fresh == nil {
		return nil, 0, errors.New("transaction height source is unavailable")
	}
	tx, height, err := s.fresh.TransactionWithHeight(ctx, txid)
	if err != nil {
		return nil, 0, err
	}
	if tx == nil || tx.TxID().String() != txid {
		return nil, 0, errors.New("source transaction is unavailable")
	}
	return tx, height, nil
}

func (s *chainBoundSource) Tx(ctx context.Context, txid string) (*transaction.Transaction, error) {
	tx, height, err := s.TransactionWithHeight(ctx, txid)
	if err == nil && s.heights != nil {
		s.heights[observedTransaction{txid, tx}] = height
	}
	return tx, err
}

func (s *chainBoundSource) TransactionHeight(_ context.Context, txid string, tx *transaction.Transaction) (uint32, error) {
	if height, ok := s.heights[observedTransaction{txid, tx}]; ok {
		return height, nil
	}
	return 0, errors.New("transaction height was not established in this verification")
}

func (s *chainBoundSource) forVerification() *chainBoundSource {
	return &chainBoundSource{fresh: s.fresh, heights: make(map[observedTransaction]uint32, 2)}
}

// ChainBoundCheckSource uses the tracking source's node-proven mined height
// or its known-unmined sentinel to establish the source's current status.
func ChainBoundCheckSource(source TransactionWithHeightSource) SourceChecker {
	fresh := ChainBoundSource(source)
	return func(ctx context.Context, txid string) (*transaction.Transaction, SourceStatus, error) {
		tx, height, err := fresh.TransactionWithHeight(ctx, txid)
		if err != nil {
			return nil, "", err
		}
		if height == UnminedTransactionHeight {
			return tx, SourceMempool, nil
		}
		return tx, SourceMined, nil
	}
}
