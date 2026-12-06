package channels

import (
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/hex"
	"math/big"
	"testing"

	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
)

func TestConfirmedTwinGetsReissuedRefundAgainstNewTxid(t *testing.T) {
	f := newChannelFixture(t, 1)
	f.fund()
	twin, twinBEEF := resignedDeposit(t, f, nil)
	response, err := f.service.Reissue(f.ctx, f.channelID, f.record.PayerIdentityKey, twinBEEF, 0)
	if err != nil {
		t.Fatal(err)
	}
	updated, _ := f.store.Get(f.channelID)
	if updated.State != StateActive || updated.DepositTxID != twin.TxID().String() || updated.DepositVout != 0 || response.RefundSig != updated.RefundSignature {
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

func TestReissueRefusesChangedOutput(t *testing.T) {
	f := newChannelFixture(t, 1)
	f.fund()
	_, twinBEEF := resignedDeposit(t, f, func(tx *transaction.Transaction) {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: scriptBytes(0x51)})
	})
	if _, err := f.service.Reissue(f.ctx, f.channelID, f.record.PayerIdentityKey, twinBEEF, 0); ErrorCode(err) != CodeReissueRefused {
		t.Fatalf("changed-output reissue = %v", err)
	}
	record, _ := f.store.Get(f.channelID)
	if record.DepositTxID != f.deposit.TxID().String() || record.State != StateAwaitingConfirmation {
		t.Fatal("changed-output refusal changed the channel")
	}
}

func resignedDeposit(t *testing.T, f *channelFixture, mutate func(*transaction.Transaction)) (*transaction.Transaction, []byte) {
	t.Helper()
	twin := f.deposit.Clone()
	twin.MerklePath = nil
	if mutate != nil {
		mutate(twin)
	}
	digest, err := twin.CalcInputSignatureHash(0, sighash.AllForkID)
	if err != nil {
		t.Fatal(err)
	}
	funder := fixedKey(23)
	r, s, err := ecdsa.Sign(rand.Reader, (*ecdsa.PrivateKey)(funder), digest)
	if err != nil {
		t.Fatal(err)
	}
	halfOrder := new(big.Int).Rsh(new(big.Int).Set(funder.Curve.Params().N), 1)
	if s.Cmp(halfOrder) > 0 {
		s.Sub(funder.Curve.Params().N, s)
	}
	der, err := (&ec.Signature{R: r, S: s}).ToDER()
	if err != nil {
		t.Fatal(err)
	}
	signature := append(der, byte(sighash.AllForkID))
	pub := funder.PubKey().Compressed()
	unlock := append([]byte{byte(len(signature))}, signature...)
	unlock = append(unlock, byte(len(pub)))
	unlock = append(unlock, pub...)
	twin.Inputs[0].UnlockingScript = script.NewFromBytes(unlock)
	setProof(twin, 91)
	f.chain.roots[91] = *twin.TxID()
	beef, err := twin.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	return twin, beef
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
	if _, err := f.service.Reissue(f.ctx, f.channelID, f.record.PayerIdentityKey, beef, 0); ErrorCode(err) != CodeReissueRefused {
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
