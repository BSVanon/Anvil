package api

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
)

// TestAdmittedTollOutputInternalizesInOwnerToolboxWallet proves the owner's
// half of the protocol with the real go-wallet-toolbox wallet. The node
// derives the script from a key ID and the owner's public key, and delivers a
// receipt with the message; the owner's wallet internalizes the paid output
// using only that receipt and the transaction.
func TestAdmittedTollOutputInternalizesInOwnerToolboxWallet(t *testing.T) {
	ownerRoot, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	ownerWallet := newBRC105ToolboxWallet(t, ownerRoot)
	payer := newBRC121Payer()

	q := newQueueRig(t, capbox.Options{}, nil)
	owner := ownerRoot.PubKey().ToDERHex()
	pool, err := q.store.CreatePool(owner)
	if err != nil {
		t.Fatal(err)
	}
	item := apiTollItem(1)
	if _, err := q.store.PublishItems(owner, pool.ID, [][]byte{item}); err != nil {
		t.Fatal(err)
	}
	view, _, err := q.store.Create(owner, capbox.QueueOptions{
		Mode: ptrString(capbox.ModePaid), TollSats: ptrUint64(25), TollPoolID: ptrString(pool.ID),
	})
	if err != nil {
		t.Fatal(err)
	}
	quote, err := q.store.Quote(view.ID, "payer")
	if err != nil {
		t.Fatal(err)
	}
	locking := script.Script(quote.Script)

	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID: payer.source.TxID(), SourceTxOutIndex: 0,
		SequenceNumber: 0xffffffff, SourceTransaction: payer.source,
	})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 25, LockingScript: &locking})
	unlock, _ := p2pkh.Unlock(payer.funding, nil)
	tx.Inputs[0].UnlockingScriptTemplate = unlock
	if err := tx.Sign(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.store.SendPaid(capbox.PaidSendRequest{
		TxID: tx.TxID().String(),
		ID:   view.ID, QuoteID: quote.ID, Body: []byte("admitted"), NodeFeeOutput: 1,
		PaidOutputs: []capbox.PaidOutput{{Index: 0, Script: quote.Script, Satoshis: 25}},
	}); err != nil {
		t.Fatalf("node admission: %v", err)
	}

	stored, err := q.srv.msgStore.List(owner, capbox.DefaultMessageBox)
	if err != nil || len(stored) != 1 || stored[0].Toll == nil {
		t.Fatalf("delivered = %+v err=%v", stored, err)
	}
	receipt := stored[0].Toll
	if receipt.TxID != tx.TxID().String() || receipt.Vout != 0 || receipt.Satoshis != 25 {
		t.Fatalf("receipt = %+v", receipt)
	}
	prefix, err := base64.StdEncoding.DecodeString(receipt.DerivationPrefix)
	if err != nil {
		t.Fatal(err)
	}
	suffix, err := base64.StdEncoding.DecodeString(receipt.DerivationSuffix)
	if err != nil {
		t.Fatal(err)
	}
	sender, err := ec.PublicKeyFromString(receipt.SenderIdentityKey)
	if err != nil {
		t.Fatal(err)
	}

	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	result, err := ownerWallet.InternalizeAction(context.Background(), sdk.InternalizeActionArgs{
		Tx: atomic,
		Outputs: []sdk.InternalizeOutput{{
			OutputIndex: uint32(receipt.Vout),
			Protocol:    sdk.InternalizeProtocolWalletPayment,
			PaymentRemittance: &sdk.Payment{
				DerivationPrefix: prefix, DerivationSuffix: suffix, SenderIdentityKey: sender,
			},
		}},
		Description: "Queue owner toll",
	}, "toll-owner-test")
	if err != nil || result == nil || !result.Accepted {
		t.Fatalf("owner internalize: result=%+v err=%v", result, err)
	}
}

func ptrString(v string) *string { return &v }
func ptrUint64(v uint64) *uint64 { return &v }
