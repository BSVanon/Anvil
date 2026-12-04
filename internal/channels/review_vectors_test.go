package channels

import (
	"bytes"
	"encoding/hex"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	hash "github.com/bsv-blockchain/go-sdk/primitives/hash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
	"github.com/bsv-blockchain/go-sdk/transaction/template/p2pkh"
)

func TestFundRefusesMissingAncestorAndWrongRoot(t *testing.T) {
	t.Run("missing unmined ancestor", func(t *testing.T) {
		fixture := newChannelFixture(t, 1)
		graph, _, subject, err := transaction.ParseBeef(fixture.fundBEEF)
		if err != nil {
			t.Fatal(err)
		}
		graph.MakeTxidOnly(fixture.deposit.Inputs[0].SourceTXID)
		beef, err := graph.AtomicBytes(subject)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.service.Fund(fixture.ctx, fixture.channelID, fixture.record.PayerIdentityKey, beef); ErrorCode(err) != CodeMalformed {
			t.Fatalf("missing-ancestor fund = %v", err)
		}
	})

	t.Run("wrong root", func(t *testing.T) {
		fixture := newChannelFixture(t, 1)
		fixture.chain.roots[50] = chainhash.Hash{1}
		if _, err := fixture.service.Fund(fixture.ctx, fixture.channelID, fixture.record.PayerIdentityKey, fixture.fundBEEF); ErrorCode(err) != CodeMalformed {
			t.Fatalf("wrong-root fund = %v", err)
		}
	})
}

func TestFundRefusesReversedAndForeignNodeKeys(t *testing.T) {
	for name, channelByte := range map[string]string{"node payer order": "51", "foreign node": "52"} {
		t.Run(name, func(t *testing.T) {
			fixture := newChannelFixture(t, 1)
			channelID := strings.Repeat(channelByte, 32)
			payer, node, err := DeriveKeys(fixture.ctx, fixture.nodeWallet, channelID, fixture.record.PayerIdentityKey)
			if err != nil {
				t.Fatal(err)
			}
			var lockingScript *script.Script
			if name == "node payer order" {
				lockingScript, err = ChannelScript(node.Compressed(), payer.Compressed())
			} else {
				lockingScript, err = ChannelScript(payer.Compressed(), fixedKey(53).PubKey().Compressed())
			}
			if err != nil {
				t.Fatal(err)
			}
			deposit, beef := depositWithChannelScript(t, fixture, lockingScript)
			_, err = fixture.service.Open(fixture.ctx, OpenRequest{
				ChannelID: channelID, PayerIdentityKey: fixture.record.PayerIdentityKey,
				DepositTxID: deposit.TxID().String(), DepositValue: 10_000, RefundLockTime: 150, Fee: 100,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fixture.service.Fund(fixture.ctx, channelID, fixture.record.PayerIdentityKey, beef); ErrorCode(err) != CodeTermsViolation {
				t.Fatalf("invalid channel script fund = %v", err)
			}
		})
	}
}

func TestFundAcceptsUncompressedP2PKHFundingKey(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	channelID := strings.Repeat("55", 32)
	payer, node, err := DeriveKeys(fixture.ctx, fixture.nodeWallet, channelID, fixture.record.PayerIdentityKey)
	if err != nil {
		t.Fatal(err)
	}
	channelScript, err := ChannelScript(payer.Compressed(), node.Compressed())
	if err != nil {
		t.Fatal(err)
	}
	funder := fixedKey(56)
	uncompressed := funder.PubKey().Uncompressed()
	fundingScriptBytes := append([]byte{0x76, 0xa9, 0x14}, hash.Hash160(uncompressed)...)
	fundingScriptBytes = append(fundingScriptBytes, 0x88, 0xac)
	fundingScript := script.NewFromBytes(fundingScriptBytes)
	funding := transaction.NewTransaction()
	funding.Version = 1
	funding.AddOutput(&transaction.TransactionOutput{Satoshis: 20_000, LockingScript: fundingScript})
	setProof(funding, 50)
	fixture.chain.roots[50] = *funding.TxID()

	deposit, err := BuildDeposit([]FundingInput{{
		TxID: funding.TxID().String(), SourceOutput: funding.Outputs[0],
	}}, []*transaction.TransactionOutput{{Satoshis: 10_000, LockingScript: channelScript}})
	if err != nil {
		t.Fatal(err)
	}
	deposit.Inputs[0].SourceTransaction = funding
	digest, err := deposit.CalcInputSignatureHash(0, sighash.Flag(0x41))
	if err != nil {
		t.Fatal(err)
	}
	signature, err := funder.Sign(digest)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := signature.ToDER()
	unlock := script.NewFromBytes(nil)
	if err := unlock.AppendPushData(append(der, byte(0x41))); err != nil {
		t.Fatal(err)
	}
	if err := unlock.AppendPushData(uncompressed); err != nil {
		t.Fatal(err)
	}
	deposit.Inputs[0].UnlockingScript = unlock
	beef, err := deposit.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.service.Open(fixture.ctx, OpenRequest{
		ChannelID: channelID, PayerIdentityKey: fixture.record.PayerIdentityKey,
		DepositTxID: deposit.TxID().String(), DepositValue: 10_000, RefundLockTime: 150, Fee: 100,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.service.Fund(fixture.ctx, channelID, fixture.record.PayerIdentityKey, beef); err != nil {
		t.Fatalf("uncompressed P2PKH fund = %v", err)
	}
}

func depositWithChannelScript(t *testing.T, fixture *channelFixture, lockingScript *script.Script) (*transaction.Transaction, []byte) {
	t.Helper()
	flag := sighash.AllForkID
	template, err := p2pkh.Unlock(fixedKey(23), &flag)
	if err != nil {
		t.Fatal(err)
	}
	deposit := transaction.NewTransaction()
	deposit.Version = 1
	deposit.AddInputFromTx(fixture.deposit.Inputs[0].SourceTransaction, 0, template)
	deposit.AddOutput(&transaction.TransactionOutput{Satoshis: 10_000, LockingScript: lockingScript})
	if err := deposit.Sign(); err != nil {
		t.Fatal(err)
	}
	beef, err := deposit.AtomicBEEF(false)
	if err != nil {
		t.Fatal(err)
	}
	return deposit, beef
}

func TestRestartRefusesLowerAndReplayedAcceptedUpdate(t *testing.T) {
	fixture := activeChannelFixture(t)
	lowerSignature, replaySignature := fixture.signature(100), fixture.signature(200)
	accepted, err := fixture.service.AcceptUpdate(fixture.ctx, Update{
		ChannelID: fixture.channelID, Sequence: 2, Amount: 200, Signature: replaySignature,
	})
	if err != nil || accepted.LastSequence != 2 || accepted.LastAmount != 200 {
		t.Fatalf("initial update = %+v, %v", accepted, err)
	}
	reopened, err := OpenStore(filepath.Dir(fixture.store.dir))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(fixture.ctx, fixture.service.config, reopened, fixture.nodeWallet, fixture.chain, fixture.proofs)
	if err != nil {
		t.Fatal(err)
	}
	for name, update := range map[string]Update{
		"lower":  {ChannelID: fixture.channelID, Sequence: 1, Amount: 100, Signature: lowerSignature},
		"replay": {ChannelID: fixture.channelID, Sequence: 2, Amount: 200, Signature: replaySignature},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := service.AcceptUpdate(fixture.ctx, update); ErrorCode(err) != CodeStale {
				t.Fatalf("restart %s = %v", name, err)
			}
		})
	}
}

func TestRefundSignatureBindsEverySpendField(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	record, _ := fixture.store.Get(fixture.channelID)
	signature, _ := hex.DecodeString(record.RefundSignature)
	nodeKey, _ := parsePublicKey(record.NodeKey)
	original, _ := refundFor(record)
	originalDigest, _ := SignatureHashFor(original)
	if err := verifyTransactionSignature(signature, originalDigest, nodeKey); err != nil {
		t.Fatal(err)
	}
	for name, mutate := range map[string]func(*Record){
		"txid":  func(r *Record) { r.DepositTxID = strings.Repeat("ab", 32) },
		"vout":  func(r *Record) { r.DepositVout++ },
		"value": func(r *Record) { r.DepositValue++ },
		"lock":  func(r *Record) { r.RefundLockTime++ },
	} {
		t.Run(name, func(t *testing.T) {
			changed := cloneRecord(record)
			mutate(changed)
			refund, err := refundFor(changed)
			if err != nil {
				t.Fatal(err)
			}
			digest, err := SignatureHashFor(refund)
			if err != nil {
				t.Fatal(err)
			}
			if err := verifyTransactionSignature(signature, digest, nodeKey); err == nil {
				t.Fatal("refund signature verified after mutation")
			}
		})
	}
	t.Run("channel script only", func(t *testing.T) {
		changed, err := refundFor(record)
		if err != nil {
			t.Fatal(err)
		}
		payer, _ := hex.DecodeString(record.PayerKey)
		changedScript, err := ChannelScript(payer, fixedKey(54).PubKey().Compressed())
		if err != nil {
			t.Fatal(err)
		}
		source := changed.Inputs[0].SourceTxOutput()
		changed.Inputs[0].SetSourceTxOutput(&transaction.TransactionOutput{
			Satoshis: source.Satoshis, LockingScript: changedScript,
		})
		if !changed.Outputs[0].LockingScript.Equals(original.Outputs[0].LockingScript) {
			t.Fatal("channel-script vector also changed the payer destination")
		}
		digest, err := SignatureHashFor(changed)
		if err != nil {
			t.Fatal(err)
		}
		if err := verifyTransactionSignature(signature, digest, nodeKey); err == nil {
			t.Fatal("refund signature verified after only scriptCode changed")
		}
	})
	t.Run("source value only", func(t *testing.T) {
		changed, err := refundFor(record)
		if err != nil {
			t.Fatal(err)
		}
		source := changed.Inputs[0].SourceTxOutput()
		changed.Inputs[0].SetSourceTxOutput(&transaction.TransactionOutput{
			Satoshis: source.Satoshis + 1, LockingScript: source.LockingScript,
		})
		originalSource := original.Inputs[0].SourceTxOutput()
		if changed.Inputs[0].SourceTxOutput().Satoshis != originalSource.Satoshis+1 || !changed.Inputs[0].SourceTxOutput().LockingScript.Equals(originalSource.LockingScript) {
			t.Fatal("source-value vector changed more than the spent output's satoshis")
		}
		if len(changed.Outputs) != 1 || !bytes.Equal(changed.Outputs[0].Bytes(), original.Outputs[0].Bytes()) || changed.Hex() != original.Hex() {
			t.Fatal("source-value vector also changed the refund transaction or its payer output")
		}
		digest, err := SignatureHashFor(changed)
		if err != nil {
			t.Fatal(err)
		}
		if err := verifyTransactionSignature(signature, digest, nodeKey); err == nil {
			t.Fatal("refund signature verified after only the spent output's satoshis changed")
		}
	})
}

func TestChannelSighashIsLiteralAllForkID(t *testing.T) {
	fixture := newChannelFixture(t, 1)
	refund, err := refundFor(fixture.record)
	if err != nil {
		t.Fatal(err)
	}
	got, err := SignatureHashFor(refund)
	if err != nil {
		t.Fatal(err)
	}
	want, err := refund.CalcInputSignatureHash(0, sighash.Flag(0x41))
	if err != nil {
		t.Fatal(err)
	}
	if byte(SignatureHash) != 0x41 || !bytes.Equal(got, want) {
		t.Fatalf("channel sighash = 0x%x, digest %x want %x", byte(SignatureHash), got, want)
	}
}
