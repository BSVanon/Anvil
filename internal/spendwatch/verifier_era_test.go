package spendwatch

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type verifierEraChain struct {
	tip   uint32
	roots map[uint32]chainhash.Hash
}

func (c verifierEraChain) IsValidRootForHeight(_ context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	want, ok := c.roots[height]
	return ok && root != nil && want.Equal(*root), nil
}

func (c verifierEraChain) CurrentHeight(context.Context) (uint32, error) { return c.tip, nil }

type verifierEraSource struct {
	resolveTxSource
	chain verifierEraChain
}

func (s verifierEraSource) TransactionHeight(ctx context.Context, _ string, tx *transaction.Transaction) (uint32, error) {
	if tx.MerklePath == nil {
		return UnminedTransactionHeight, nil
	}
	ok, err := tx.MerklePath.Verify(ctx, tx.TxID(), s.chain)
	if err != nil || !ok {
		return 0, errors.New("height is not proven")
	}
	return tx.MerklePath.BlockHeight, nil
}

func mineVerifierTransaction(tx *transaction.Transaction, height uint32) chainhash.Hash {
	yes := true
	txid := tx.TxID()
	tx.MerklePath = transaction.NewMerklePath(height, [][]*transaction.PathElement{{{
		Offset: 0, Hash: txid, Txid: &yes,
	}}})
	return *txid
}

type pathOnlyTransactionSource map[string]*transaction.Transaction

func (s pathOnlyTransactionSource) Tx(_ context.Context, txid string) (*transaction.Transaction, error) {
	if tx := s[txid]; tx != nil {
		return tx, nil
	}
	return nil, errors.New("transaction not found")
}

func TestScriptVerifierRejectsPathlessTransactionWithoutKnownUnminedStatus(t *testing.T) {
	lock := script.Script{script.OpRETURN}
	source := transaction.NewTransaction()
	source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	spend := transaction.NewTransaction()
	spend.AddInput(&transaction.TransactionInput{
		SourceTXID: source.TxID(), SourceTxOutIndex: 0,
		UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
	})
	transactions := pathOnlyTransactionSource{
		source.TxID().String(): source, spend.TxID().String(): spend,
	}

	if _, err := ScriptVerifier(transactions)(t.Context(), source.TxID().String()+"_0", spend.TxID().String()); err == nil {
		t.Fatal("a path-less source with no known-unmined status selected current-era rules")
	}
}

func TestScriptVerifierUsesTheSourceOutputsPreGenesisEra(t *testing.T) {
	lock := script.Script{script.OpRETURN}
	source := transaction.NewTransaction()
	source.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	root := mineVerifierTransaction(source, 600_000)
	spend := transaction.NewTransaction()
	spend.AddInput(&transaction.TransactionInput{
		SourceTXID: source.TxID(), SourceTxOutIndex: 0,
		UnlockingScript: &script.Script{}, SequenceNumber: transaction.DefaultSequenceNumber,
	})
	transactions := resolveTxSource{txs: map[string]*transaction.Transaction{
		source.TxID().String(): source, spend.TxID().String(): spend,
	}}
	chain := verifierEraChain{tip: 900_000, roots: map[uint32]chainhash.Hash{600_000: root}}

	_, err := ScriptVerifier(verifierEraSource{resolveTxSource: transactions, chain: chain})(
		context.Background(), source.TxID().String()+"_0", spend.TxID().String())
	if err == nil {
		t.Fatal("pre-Genesis OP_RETURN output was accepted under current-era rules")
	}
}

type rejectingHeightSource struct{ resolveTxSource }

func (rejectingHeightSource) TransactionHeight(context.Context, string, *transaction.Transaction) (uint32, error) {
	return 0, errors.New("height is not proven")
}

func TestCheckDetailedReturnsUnknownWhenSourceHeightCannotBeProven(t *testing.T) {
	source, spend, transactions := genuineSpend()
	unproven := rejectingHeightSource{transactions}
	stub := newProviderStub(t).set(txsource.BananaBlocks, answerSpentBy(spend.TxID().String())).
		set(txsource.Bitails, answerUnspent)
	w := New(Config{
		RequestGap: time.Millisecond,
		Providers:  stub.providers(t, txsource.BananaBlocks, txsource.Bitails),
		Verifier:   ScriptVerifier(unproven),
		Source: func(context.Context, string) (*transaction.Transaction, SourceStatus, error) {
			return source, SourceMined, nil
		},
	})

	got, err := w.CheckDetailed(context.Background(), source.TxID().String()+"_0")
	if err != nil || got.Status != StatusUnknown || got.Reason != ReasonProvidersDisagree {
		t.Fatalf("result=%+v err=%v, want unknown/providers_disagree", got, err)
	}
}
