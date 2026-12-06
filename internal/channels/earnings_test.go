package channels

import (
	"bytes"
	"context"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// The stored derivation resolves, through the wallet's ForSelf public key as
// Withdraw asks for it, to the key the close pays the node with.
func TestEarningsDerivationResolvesToTheCloseNodeKey(t *testing.T) {
	f, scheduler, _, _ := scheduledFixture(t)
	f.accept(1, 100)
	f.chain.height = 140
	scheduler.Pass(f.ctx)
	record, _ := f.store.Get(f.channelID)
	closeTx, err := transaction.NewTransactionFromHex(record.CloseTx)
	if err != nil {
		t.Fatal(err)
	}
	index, ok, err := nodeOutputIndex(record, closeTx)
	if err != nil || !ok || index != 0 || closeTx.Outputs[index].Satoshis != 100 {
		t.Fatalf("node output = %d ok=%v err=%v", index, ok, err)
	}
	derivation := EarningsDerivation(record)
	if derivation.KeyID != f.channelID || derivation.Counterparty != record.PayerIdentityKey || derivation.Protocol.Protocol != ProtocolName || derivation.Protocol.SecurityLevel != 2 {
		t.Fatalf("derivation = %+v", derivation)
	}
	counterparty, err := parsePublicKey(derivation.Counterparty)
	if err != nil {
		t.Fatal(err)
	}
	forSelf := true
	key, err := f.nodeWallet.GetPublicKey(context.Background(), wallet.GetPublicKeyArgs{
		EncryptionArgs: wallet.EncryptionArgs{
			ProtocolID: derivation.Protocol, KeyID: derivation.KeyID,
			Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: counterparty},
		},
		ForSelf: &forSelf,
	}, Originator)
	if err != nil {
		t.Fatal(err)
	}
	address, err := script.NewAddressFromPublicKey(key.PublicKey, true)
	if err != nil {
		t.Fatal(err)
	}
	want, err := P2PKHScript(key.PublicKey.Compressed())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(*closeTx.Outputs[index].LockingScript, *want) {
		t.Fatalf("the derived key %s does not own the close's node output", address.AddressString)
	}
	// Nothing is inserted for a record that is not closed with its proof.
	completed, err := wallet.NewCompletedProtoWallet(fixedKey(21))
	if err != nil {
		t.Fatal(err)
	}
	pot := NewEarningsPot(completed)
	if err := pot.InternalizeClose(f.ctx, record); err == nil {
		t.Fatal("a closing record without a proof was accepted for the pot")
	}
	if NewEarningsPot(nil) != nil {
		t.Fatal("a nil wallet made a pot")
	}
}
