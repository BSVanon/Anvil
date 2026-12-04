package channels

import (
	"encoding/hex"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

func TestConfirmedTwinGetsReissuedRefundAgainstNewTxid(t *testing.T) {
	f := newChannelFixture(t, 1)
	f.fund()
	record, _ := f.store.Get(f.channelID)
	payer, _ := hex.DecodeString(record.PayerKey)
	node, _ := hex.DecodeString(record.NodeKey)
	channelScript, _ := ChannelScript(payer, node)
	funder := fixedKey(23)
	funderScript, _ := P2PKHScript(funder.PubKey().Compressed())
	flag := sighash.AllForkID
	template, _ := p2pkh.Unlock(funder, &flag)
	twin := transaction.NewTransaction()
	twin.Version = 1
	twin.AddInputFromTx(f.deposit.Inputs[0].SourceTransaction, 0, template)
	twin.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: funderScript})
	twin.AddOutput(&transaction.TransactionOutput{Satoshis: record.DepositValue, LockingScript: channelScript})
	if err := twin.Sign(); err != nil {
		t.Fatal(err)
	}
	setProof(twin, 91)
	twinBEEF, err := twin.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	response, err := f.service.Reissue(f.ctx, f.channelID, twinBEEF, 1)
	if err != nil {
		t.Fatal(err)
	}
	updated, _ := f.store.Get(f.channelID)
	if updated.State != StateActive || updated.DepositTxID != twin.TxID().String() || updated.DepositVout != 1 || response.RefundSig != updated.RefundSignature {
		t.Fatalf("reissued channel = %+v", updated)
	}
	refund, err := refundFor(updated)
	if err != nil {
		t.Fatal(err)
	}
	digest, _ := SignatureHashFor(refund)
	signature, _ := hex.DecodeString(response.RefundSig)
	nodeKey, _ := parsePublicKey(updated.NodeKey)
	if err := verifyTransactionSignature(signature, digest, nodeKey); err != nil {
		t.Fatalf("reissued refund does not spend confirmed twin: %v", err)
	}
}

func TestReissueRefusesDifferentInputSet(t *testing.T) {
	f := newChannelFixture(t, 1)
	f.fund()
	twin := f.deposit.Clone()
	twin.Inputs[0].SourceTxOutIndex = 1
	setProof(twin, 91)
	beef, err := twin.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.service.Reissue(f.ctx, f.channelID, beef, 0); ErrorCode(err) != CodeReissueRefused {
		t.Fatalf("different-input reissue: %v", err)
	}
	record, _ := f.store.Get(f.channelID)
	if record.DepositTxID != f.deposit.TxID().String() || record.State != StateAwaitingConfirmation {
		t.Fatal("refused reissue changed the channel")
	}
}

func TestDepositValidationRequiresP2PKHFunding(t *testing.T) {
	f := newChannelFixture(t, 1)
	record, _ := f.store.Get(f.channelID)
	tx := f.deposit.Clone()
	anyone := scriptBytes(0x51)
	tx.Inputs[0].SourceTransaction = nil
	tx.Inputs[0].SetSourceTxOutput(&transaction.TransactionOutput{Satoshis: 20_000, LockingScript: anyone})
	if err := validateDeposit(tx, record, true); err == nil {
		t.Fatal("non-P2PKH deposit input accepted")
	}
}

func scriptBytes(raw ...byte) *script.Script { return script.NewFromBytes(raw) }
