package main

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// The funding stand-in creates a signable transaction with a wallet-owned
// input and change. The real engine verifies every PushDrop signature and
// processes the spend through both canonical lookup services.
type advertActionWallet struct {
	seedWallet
	t           *testing.T
	signable    *transaction.Transaction
	reference   string
	createCalls int
	signCalls   int
	refuse      error
	sendCalls   int
	abortCalls  int
	abortErr    error
	aborted     bool
	// unconfirmed answers an abort with Aborted=false and no error.
	unconfirmed bool
}

func (w *advertActionWallet) CreateAction(_ context.Context, args wallet.CreateActionArgs, _ string) (*wallet.CreateActionResult, error) {
	if args.Options != nil && len(args.Options.SendWith) != 0 {
		w.sendCalls++
		return &wallet.CreateActionResult{SendWithResults: []wallet.SendWithResult{
			{Txid: args.Options.SendWith[0], Status: wallet.ActionResultStatusUnproven},
		}}, nil
	}
	if len(args.Inputs) == 0 {
		outputs := make([]*transaction.TransactionOutput, 0, len(args.Outputs))
		for _, out := range args.Outputs {
			outputs = append(outputs, &transaction.TransactionOutput{LockingScript: script.NewFromBytes(out.LockingScript), Satoshis: out.Satoshis})
		}
		tx := overlaytest.SpendingTx(w.t, outputs...)
		tx.LockTime = seedNonce.Add(1)
		proof, err := transaction.NewMerklePathFromCoinbaseTxid(tx.TxID(), 2+tx.LockTime)
		if err != nil {
			return nil, err
		}
		tx.MerklePath = proof
		beef, err := tx.AtomicBEEF(false)
		return &wallet.CreateActionResult{Tx: beef}, err
	}
	w.createCalls++
	if args.Options == nil || args.Options.NoSend == nil || !*args.Options.NoSend {
		w.t.Error("manual revoke CreateAction can send")
	}
	if w.refuse != nil {
		return nil, w.refuse
	}
	beef, err := transaction.NewBeefFromBytes(args.InputBEEF)
	if err != nil {
		return nil, err
	}
	tx := transaction.NewTransaction()
	for _, input := range args.Inputs {
		parent := beef.FindTransactionForSigningByHash(&input.Outpoint.Txid)
		if parent == nil {
			return nil, errors.New("missing advert BEEF")
		}
		tx.AddInputFromTx(parent, input.Outpoint.Index, nil)
	}
	funding := overlaytest.FundingTx()
	funding.LockTime = seedNonce.Add(1)
	funding.MerklePath, err = transaction.NewMerklePathFromCoinbaseTxid(funding.TxID(), 2+funding.LockTime)
	if err != nil {
		return nil, err
	}
	tx.AddInputFromTx(funding, 0, nil)
	tx.Inputs[len(tx.Inputs)-1].UnlockingScript = script.NewFromBytes([]byte{script.OpTRUE})
	total, err := tx.TotalInputSatoshis()
	if err != nil {
		return nil, err
	}
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: script.NewFromBytes([]byte{script.OpTRUE}), Satoshis: total - advertFee})
	w.signable = tx
	w.reference = "revoke-" + strconv.Itoa(w.createCalls)
	w.aborted = false
	raw, err := tx.AtomicBEEF(false)
	return &wallet.CreateActionResult{SignableTransaction: &wallet.SignableTransaction{Tx: raw, Reference: []byte(w.reference)}}, err
}

func (w *advertActionWallet) SignAction(_ context.Context, args wallet.SignActionArgs, _ string) (*wallet.SignActionResult, error) {
	w.signCalls++
	if args.Options == nil || args.Options.NoSend == nil || !*args.Options.NoSend {
		w.t.Error("manual revoke SignAction can send")
	}
	if len(args.Spends) != len(w.signable.Inputs)-1 {
		w.t.Error("token signer was asked to sign the node fee input")
	}
	for index, spend := range args.Spends {
		w.signable.Inputs[index].UnlockingScript = script.NewFromBytes(spend.UnlockingScript)
	}
	raw, err := w.signable.AtomicBEEF(false)
	return &wallet.SignActionResult{Tx: raw, Txid: *w.signable.TxID()}, err
}

func (w *advertActionWallet) AbortAction(_ context.Context, args wallet.AbortActionArgs, _ string) (*wallet.AbortActionResult, error) {
	w.abortCalls++
	if string(args.Reference) != w.reference {
		w.t.Error("unexpected aborted reference")
	}
	if w.abortErr != nil {
		return nil, w.abortErr
	}
	if w.unconfirmed {
		return &wallet.AbortActionResult{Aborted: false}, nil
	}
	w.aborted = true
	return &wallet.AbortActionResult{Aborted: true}, nil
}
