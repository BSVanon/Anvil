package channels

import (
	"bytes"
	"context"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	ec "github.com/bsv-blockchain/go-sdk/primitives/ec"
	hash "github.com/bsv-blockchain/go-sdk/primitives/hash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

func fixedKey(value byte) *ec.PrivateKey {
	raw := make([]byte, 32)
	raw[31] = value
	key, _ := ec.PrivateKeyFromBytes(raw)
	return key
}

func protoWallet(t *testing.T, key *ec.PrivateKey) *wallet.ProtoWallet {
	t.Helper()
	w, err := wallet.NewProtoWallet(wallet.ProtoWalletArgs{Type: wallet.ProtoWalletArgsTypePrivateKey, PrivateKey: key})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func identityHex(t *testing.T, w KeyWallet) string {
	t.Helper()
	result, err := w.GetPublicKey(context.Background(), wallet.GetPublicKeyArgs{IdentityKey: true}, Originator)
	if err != nil {
		t.Fatal(err)
	}
	return result.PublicKey.ToDERHex()
}

func TestBRC42KeysAndScriptsMatchBothWallets(t *testing.T) {
	ctx := context.Background()
	nodeWallet := protoWallet(t, fixedKey(1))
	payerWallet := protoWallet(t, fixedKey(2))
	channelID := strings.Repeat("ab", 32)
	payerIdentity := identityHex(t, payerWallet)
	nodeIdentity, err := ec.PublicKeyFromString(identityHex(t, nodeWallet))
	if err != nil {
		t.Fatal(err)
	}
	payerKey, nodeKey, err := DeriveKeys(ctx, nodeWallet, channelID, payerIdentity)
	if err != nil {
		t.Fatal(err)
	}
	self, other := true, false
	payerIdentityKey, _ := ec.PublicKeyFromString(payerIdentity)
	literalArgs := wallet.EncryptionArgs{
		ProtocolID:   wallet.Protocol{SecurityLevel: 2, Protocol: "payment channel"},
		KeyID:        strings.Repeat("ab", 32),
		Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: nodeIdentity},
	}
	payerOwn, err := payerWallet.GetPublicKey(ctx, wallet.GetPublicKeyArgs{EncryptionArgs: literalArgs, ForSelf: &self}, Originator)
	if err != nil {
		t.Fatal(err)
	}
	nodeRemote, err := payerWallet.GetPublicKey(ctx, wallet.GetPublicKeyArgs{EncryptionArgs: literalArgs, ForSelf: &other}, Originator)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(payerKey.Compressed(), payerOwn.PublicKey.Compressed()) || !bytes.Equal(nodeKey.Compressed(), nodeRemote.PublicKey.Compressed()) {
		t.Fatal("BRC-42 derivation disagrees between counterparties")
	}
	if got, want := hex.EncodeToString(payerKey.Compressed()), "0364af1f0d20b145c02f6da96a072611855012030f675eca9c7d0f902233beaf6d"; got != want {
		t.Fatalf("literal BRC-42 P = %s, want %s", got, want)
	}
	if got, want := hex.EncodeToString(nodeKey.Compressed()), "03b9c5f462fc2d95779a63e59bea24eee896f8141e88693378ccc7d385bdaaacca"; got != want {
		t.Fatalf("literal BRC-42 N = %s, want %s", got, want)
	}
	if bytes.Equal(nodeKey.Compressed(), nodeIdentity.Compressed()) || bytes.Equal(payerKey.Compressed(), payerIdentityKey.Compressed()) {
		t.Fatal("channel key reused an identity key")
	}
	channelScript, err := ChannelScript(payerKey.Compressed(), nodeKey.Compressed())
	if err != nil {
		t.Fatal(err)
	}
	if len(*channelScript) != 71 || (*channelScript)[0] != 0x52 || (*channelScript)[1] != 0x21 || (*channelScript)[35] != 0x21 || (*channelScript)[69] != 0x52 || (*channelScript)[70] != 0xae {
		t.Fatalf("wrong 2-of-2 script: %x", channelScript.Bytes())
	}
	if !bytes.Equal(channelScript.Bytes()[2:35], payerKey.Compressed()) || !bytes.Equal(channelScript.Bytes()[36:69], nodeKey.Compressed()) {
		t.Fatal("channel script key order is not P then N")
	}
	if got, want := hex.EncodeToString(channelScript.Bytes()), "52210364af1f0d20b145c02f6da96a072611855012030f675eca9c7d0f902233beaf6d2103b9c5f462fc2d95779a63e59bea24eee896f8141e88693378ccc7d385bdaaacca52ae"; got != want {
		t.Fatalf("literal channel script = %s, want %s", got, want)
	}
}

func TestRefundAndSplitsPinVersionSighashAndFinality(t *testing.T) {
	payer := fixedKey(3)
	node := fixedKey(4)
	channelScript, _ := ChannelScript(payer.PubKey().Compressed(), node.PubKey().Compressed())
	payerScript, _ := P2PKHScript(payer.PubKey().Compressed())
	nodeScript, _ := P2PKHScript(node.PubKey().Compressed())
	txid := strings.Repeat("11", 32)
	refund, err := BuildRefund(txid, 2, 10_000, 100, 900_000, channelScript, payerScript)
	if err != nil {
		t.Fatal(err)
	}
	if refund.Version != 1 || refund.LockTime != 900_000 || refund.Inputs[0].SequenceNumber != RefundSequence || len(refund.Outputs) != 1 || refund.Outputs[0].Satoshis != 9_900 {
		t.Fatalf("wrong refund: %+v", refund)
	}
	wantPayerScript := append([]byte{0x76, 0xa9, 0x14}, hash.Hash160(payer.PubKey().Compressed())...)
	wantPayerScript = append(wantPayerScript, 0x88, 0xac)
	if !bytes.Equal(refund.Outputs[0].LockingScript.Bytes(), wantPayerScript) {
		t.Fatalf("refund destination = %x, want P2PKH(P) %x", refund.Outputs[0].LockingScript.Bytes(), wantPayerScript)
	}
	for _, amount := range []uint64{1, 9_900} {
		split, err := BuildSplit(txid, 2, 10_000, 100, amount, channelScript, payerScript, nodeScript)
		if err != nil {
			t.Fatal(err)
		}
		if split.Version != 1 || split.LockTime != 0 || split.Inputs[0].SequenceNumber != FinalSequence {
			t.Fatalf("split %d is not final version 1", amount)
		}
		wantOutputs := 2
		if amount == 9_900 {
			wantOutputs = 1
		}
		if len(split.Outputs) != wantOutputs || split.Outputs[0].Satoshis != amount {
			t.Fatalf("split %d outputs = %+v", amount, split.Outputs)
		}
		digest, err := SignatureHashFor(split)
		if err != nil || len(digest) != 32 {
			t.Fatalf("split sighash: %x, %v", digest, err)
		}
	}
}

func TestCanonicalSplitRawAndDigestVectors(t *testing.T) {
	channel, _ := hex.DecodeString("52210364af1f0d20b145c02f6da96a072611855012030f675eca9c7d0f902233beaf6d2103b9c5f462fc2d95779a63e59bea24eee896f8141e88693378ccc7d385bdaaacca52ae")
	payer, _ := hex.DecodeString("76a914a80cf06140c27b6dd574f5c15777bd481188a68588ac")
	node, _ := hex.DecodeString("76a9147ca087a9a8db7d9abaf82e76e1363b03c1db207a88ac")
	vectors := []struct {
		amount uint64
		raw    string
		digest string
	}{
		{1000, "010000000111111111111111111111111111111111111111111111111111111111111111110200000000ffffffff02e8030000000000001976a9147ca087a9a8db7d9abaf82e76e1363b03c1db207a88acc4220000000000001976a914a80cf06140c27b6dd574f5c15777bd481188a68588ac00000000", "74b8abcde3594b5abae748220a0006d13e3a3cb79a37e3f77240e2792032355e"},
		{9900, "010000000111111111111111111111111111111111111111111111111111111111111111110200000000ffffffff01ac260000000000001976a9147ca087a9a8db7d9abaf82e76e1363b03c1db207a88ac00000000", "043a3188b832177195d78db72d84d7d3a4ed6e0e7f2700fabb4cf958f2e32fa5"},
	}
	for _, vector := range vectors {
		split, err := BuildSplit(strings.Repeat("11", 32), 2, 10_000, 100, vector.amount, script.NewFromBytes(channel), script.NewFromBytes(payer), script.NewFromBytes(node))
		if err != nil {
			t.Fatal(err)
		}
		if got := split.Hex(); got != vector.raw {
			t.Fatalf("canonical split %d raw = %s, want %s", vector.amount, got, vector.raw)
		}
		digest, err := split.CalcInputSignatureHash(0, sighash.Flag(0x41))
		if err != nil || hex.EncodeToString(digest) != vector.digest {
			t.Fatalf("canonical split %d digest = %x, %v; want %s", vector.amount, digest, err, vector.digest)
		}
	}
}

func TestAcceptUpdateWithIndependentlyBuiltCanonicalSplit(t *testing.T) {
	fixture := activeChannelFixture(t)
	record, _ := fixture.store.Get(fixture.channelID)
	payer, _ := hex.DecodeString(record.PayerKey)
	node, _ := hex.DecodeString(record.NodeKey)
	channelBytes := append([]byte{0x52, 0x21}, payer...)
	channelBytes = append(channelBytes, 0x21)
	channelBytes = append(channelBytes, node...)
	channelBytes = append(channelBytes, 0x52, 0xae)
	payerScript := append([]byte{0x76, 0xa9, 0x14}, hash.Hash160(payer)...)
	payerScript = append(payerScript, 0x88, 0xac)
	nodeScript := append([]byte{0x76, 0xa9, 0x14}, hash.Hash160(node)...)
	nodeScript = append(nodeScript, 0x88, 0xac)
	h, _ := chainhash.NewHashFromHex(record.DepositTxID)
	split := transaction.NewTransaction()
	split.Version = 1
	input := &transaction.TransactionInput{SourceTXID: h, SourceTxOutIndex: record.DepositVout, SequenceNumber: 0xffffffff}
	input.SetSourceTxOutput(&transaction.TransactionOutput{Satoshis: record.DepositValue, LockingScript: script.NewFromBytes(channelBytes)})
	split.AddInput(input)
	const amount = uint64(100)
	split.AddOutput(&transaction.TransactionOutput{Satoshis: amount, LockingScript: script.NewFromBytes(nodeScript)})
	split.AddOutput(&transaction.TransactionOutput{Satoshis: record.DepositValue - record.Fee - amount, LockingScript: script.NewFromBytes(payerScript)})
	digest, err := split.CalcInputSignatureHash(0, sighash.Flag(0x41))
	if err != nil {
		t.Fatal(err)
	}
	literalArgs := wallet.EncryptionArgs{
		ProtocolID: wallet.Protocol{SecurityLevel: 2, Protocol: "payment channel"}, KeyID: fixture.channelID,
		Counterparty: wallet.Counterparty{Type: wallet.CounterpartyTypeOther, Counterparty: fixture.nodeID},
	}
	result, err := fixture.payerWallet.CreateSignature(fixture.ctx, wallet.CreateSignatureArgs{EncryptionArgs: literalArgs, HashToDirectlySign: digest}, Originator)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := result.Signature.ToDER()
	accepted, err := fixture.service.AcceptUpdate(fixture.ctx, Update{
		ChannelID: fixture.channelID, Sequence: 1, Amount: amount,
		Signature: hex.EncodeToString(append(der, byte(0x41))),
	})
	if err != nil || accepted.LastAmount != amount || accepted.LastSequence != 1 {
		t.Fatalf("independently signed canonical update = %+v, %v", accepted, err)
	}
}

func TestTransactionSignaturesRequireStrictLowSAllForkID(t *testing.T) {
	digest := bytes.Repeat([]byte{0x42}, 32)
	sig, err := fixedKey(5).Sign(digest)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := sig.ToDER()
	valid := append(append([]byte(nil), der...), byte(SignatureHash))
	if err := validateTransactionSignature(valid); err != nil {
		t.Fatalf("canonical signature refused: %v", err)
	}
	wrongHash := append([]byte(nil), valid...)
	wrongHash[len(wrongHash)-1] = 0x01
	if err := validateTransactionSignature(wrongHash); err == nil {
		t.Fatal("signature without FORKID accepted")
	}
	high := &ec.Signature{R: new(big.Int).Set(sig.R), S: new(big.Int).Sub(ec.S256().N, sig.S)}
	highDER, _ := high.ToDER()
	if err := validateTransactionSignature(append(highDER, byte(SignatureHash))); err == nil {
		t.Fatal("high-S signature accepted")
	}
	badDER, _ := hex.DecodeString("30070202000102010141")
	if err := validateTransactionSignature(badDER); err == nil {
		t.Fatal("non-minimal DER signature accepted")
	}
}

func TestDepositBuilderIsVersionOneAndFinal(t *testing.T) {
	locking, _ := P2PKHScript(fixedKey(6).PubKey().Compressed())
	deposit, err := BuildDeposit([]FundingInput{{TxID: strings.Repeat("22", 32), SourceOutput: &transaction.TransactionOutput{Satoshis: 1000, LockingScript: locking}}}, []*transaction.TransactionOutput{{Satoshis: 900, LockingScript: locking}})
	if err != nil {
		t.Fatal(err)
	}
	if deposit.Version != 1 || deposit.Inputs[0].SequenceNumber != FinalSequence {
		t.Fatalf("deposit version/finality = %d/%x", deposit.Version, deposit.Inputs[0].SequenceNumber)
	}
	nonP2PKH, _ := ChannelScript(fixedKey(6).PubKey().Compressed(), fixedKey(7).PubKey().Compressed())
	if _, err := BuildDeposit([]FundingInput{{TxID: strings.Repeat("22", 32), SourceOutput: &transaction.TransactionOutput{Satoshis: 1000, LockingScript: nonP2PKH}}}, []*transaction.TransactionOutput{{Satoshis: 900, LockingScript: locking}}); err == nil {
		t.Fatal("deposit builder accepted a non-P2PKH funding output")
	}
}

func TestCloseBuilderOnlyAssemblesFinalVersionOneSplit(t *testing.T) {
	payer := fixedKey(7)
	node := fixedKey(8)
	channelScript, _ := ChannelScript(payer.PubKey().Compressed(), node.PubKey().Compressed())
	payerScript, _ := P2PKHScript(payer.PubKey().Compressed())
	nodeScript, _ := P2PKHScript(node.PubKey().Compressed())
	split, _ := BuildSplit(strings.Repeat("33", 32), 0, 1000, 10, 100, channelScript, payerScript, nodeScript)
	digest, _ := SignatureHashFor(split)
	payerSig, _ := payer.Sign(digest)
	nodeSig, _ := node.Sign(digest)
	payerDER, _ := payerSig.ToDER()
	nodeDER, _ := nodeSig.ToDER()
	closeTx, err := BuildClose(split, append(payerDER, byte(SignatureHash)), append(nodeDER, byte(SignatureHash)))
	if err != nil {
		t.Fatal(err)
	}
	if closeTx.Version != 1 || closeTx.LockTime != 0 || closeTx.Inputs[0].SequenceNumber != FinalSequence || closeTx.Inputs[0].UnlockingScript == nil {
		t.Fatalf("close is not a final version-1 split: %+v", closeTx)
	}
	if closeTx.Size() > 266 {
		t.Fatalf("close size = %d, want at most 266", closeTx.Size())
	}
	nonFinal := split.Clone()
	nonFinal.Inputs[0].SequenceNumber = RefundSequence
	if _, err := BuildClose(nonFinal, append(payerDER, byte(SignatureHash)), append(nodeDER, byte(SignatureHash))); err == nil {
		t.Fatal("non-final close accepted")
	}
}
