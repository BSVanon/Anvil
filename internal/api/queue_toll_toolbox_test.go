package api

import (
	"context"
	"encoding/base64"
	"testing"

	"github.com/BSVanon/Anvil/internal/capbox"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
	sdk "github.com/bsv-blockchain/go-sdk/wallet"
	"github.com/bsv-blockchain/go-wallet-toolbox/pkg/brc29"
)

// TestAdmittedTollOutputInternalizesInOwnerToolboxWallet proves the owner's
// half of the protocol with the real go-wallet-toolbox wallet. The node sees
// only the locking script and transaction output; the derivation data remains
// with the owner and is supplied only to that owner's wallet here.
func TestAdmittedTollOutputInternalizesInOwnerToolboxWallet(t *testing.T) {
	ownerRoot, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	ownerWallet := newBRC105ToolboxWallet(t, ownerRoot)
	payer := newBRC121Payer()
	_, anyone := sdk.AnyoneKey()
	prefix, suffix := []byte("owner-prefix"), []byte("quote-1")
	keyID := brc29.KeyID{
		DerivationPrefix: base64.StdEncoding.EncodeToString(prefix),
		DerivationSuffix: base64.StdEncoding.EncodeToString(suffix),
	}
	locking, err := brc29.LockForSelf(brc29.PubHex(anyone.ToDERHex()), keyID, sdk.NewKeyDeriver(ownerRoot))
	if err != nil {
		t.Fatal(err)
	}

	q := newQueueRig(t, capbox.Options{}, nil)
	owner := ownerRoot.PubKey().ToDERHex()
	pool, err := q.store.CreatePool(owner)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.store.PublishItems(owner, pool.ID, [][]byte{[]byte(*locking)}); err != nil {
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

	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{
		SourceTXID: payer.source.TxID(), SourceTxOutIndex: 0,
		SequenceNumber: 0xffffffff, SourceTransaction: payer.source,
	})
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 25, LockingScript: locking})
	unlock, _ := p2pkh.Unlock(payer.funding, nil)
	tx.Inputs[0].UnlockingScriptTemplate = unlock
	if err := tx.Sign(); err != nil {
		t.Fatal(err)
	}
	if _, err := q.store.SendPaid(capbox.PaidSendRequest{TxID: testTxID, 
		ID: view.ID, QuoteID: quote.ID, Body: []byte("admitted"), NodeFeeOutput: 1,
		PaidOutputs: []capbox.PaidOutput{{Index: 0, Script: []byte(*locking), Satoshis: 25}},
	}); err != nil {
		t.Fatalf("node admission: %v", err)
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
			OutputIndex: 0,
			Protocol:    sdk.InternalizeProtocolWalletPayment,
			PaymentRemittance: &sdk.Payment{
				DerivationPrefix: prefix, DerivationSuffix: suffix, SenderIdentityKey: anyone,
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
