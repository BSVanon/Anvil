package main

import (
	"context"
	"testing"

	"github.com/bsv-blockchain/go-overlay-discovery-services/pkg/ship"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// The pre-check runs the real SHIP manager on the root alone: an unmined
// advert whose parent is absent is still admitted (admission is output-local),
// and an output that is not an advert is refused. A library upgrade that made
// SHIP admission read ancestors would fail here.
func TestGASPRootPrecheckRealSHIPManagerIsOutputLocal(t *testing.T) {
	ctx := context.Background()
	priv, err := ec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	signer, err := wallet.NewCompletedProtoWallet(priv)
	if err != nil {
		t.Fatal(err)
	}
	pd := &pushdrop.PushDrop{Wallet: signer}
	lock, err := pd.Lock(ctx,
		[][]byte{[]byte(overlay.ProtocolSHIP), priv.PubKey().ToDER(), []byte("https://node.example"), []byte("tm_example")},
		wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: string(overlay.ProtocolSHIP.ID())},
		"1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, true, true, pushdrop.LockBefore)
	if err != nil {
		t.Fatal(err)
	}
	parent := chainhash.DoubleHashH([]byte("absent unmined parent"))
	tx := transaction.NewTransaction()
	tx.AddInput(&transaction.TransactionInput{SourceTXID: &parent, SourceTxOutIndex: 0, SequenceNumber: 0xffffffff, UnlockingScript: &script.Script{}})
	plain := script.Script([]byte{0x51})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: lock, Satoshis: 1})
	tx.AddOutput(&transaction.TransactionOutput{LockingScript: &plain, Satoshis: 1})

	eng, _ := newMemberSyncEngine(t, false)
	eng.RegisterTopicManager("tm_ship", ship.NewTopicManager(nil, nil))
	precheck := newGASPRootPrecheck(eng, "tm_ship")
	if precheck == nil {
		t.Fatal("tm_ship did not offer a root pre-check")
	}
	if admitted, err := precheck.check(ctx, tx.Hex(), 0); err != nil || !admitted {
		t.Fatalf("advert output: admitted=%v err=%v; want true", admitted, err)
	}
	if admitted, err := precheck.check(ctx, tx.Hex(), 1); err != nil || admitted {
		t.Fatalf("plain output: admitted=%v err=%v; want false", admitted, err)
	}
}
