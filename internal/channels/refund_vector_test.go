package channels

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"testing"

	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	sighash "github.com/bsv-blockchain/go-sdk/transaction/sighash"
)

// The refund vector was computed outside Go (Python hashlib, BIP143 with
// FORKID) and is assembled again below from bytes, without go-sdk. It pins the
// deposit txid in wire order, vout 2, the 10000-satoshi source value and the
// P,N channel script, the sole 9900-satoshi P2PKH(P) output, version 1,
// sequence 0xfffffffe, lock 850123 and the 0x41 sighash type.
const (
	refundVectorTxID     = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	refundVectorP        = "0364af1f0d20b145c02f6da96a072611855012030f675eca9c7d0f902233beaf6d"
	refundVectorN        = "03b9c5f462fc2d95779a63e59bea24eee896f8141e88693378ccc7d385bdaaacca"
	refundVectorChannel  = "52210364af1f0d20b145c02f6da96a072611855012030f675eca9c7d0f902233beaf6d2103b9c5f462fc2d95779a63e59bea24eee896f8141e88693378ccc7d385bdaaacca52ae"
	refundVectorPayer    = "76a914a80cf06140c27b6dd574f5c15777bd481188a68588ac"
	refundVectorRaw      = "01000000011f1e1d1c1b1a191817161514131211100f0e0d0c0b0a090807060504030201000200000000feffffff01ac260000000000001976a914a80cf06140c27b6dd574f5c15777bd481188a68588accbf80c00"
	refundVectorPreimage = "010000002a0ed0215b68075b57203df2ebfb8bbcdac0e2a389453c1266b368198c14563218606b350cd8bf565266bc352f0caddcf01e8fa789dd8a15386327cf8cabe1981f1e1d1c1b1a191817161514131211100f0e0d0c0b0a09080706050403020100020000004752210364af1f0d20b145c02f6da96a072611855012030f675eca9c7d0f902233beaf6d2103b9c5f462fc2d95779a63e59bea24eee896f8141e88693378ccc7d385bdaaacca52ae1027000000000000feffffff3996793d9a1c645afd4cd759fafd9eaa4c22f58e08a7c1b8e7c3c00f05b810a6cbf80c0041000000"
	refundVectorDigest   = "58c5091e78b316d779b10114f7898ae73a27e8ec03815885b4190ceb14c5c6bc"
)

func doubleSHA256(parts ...[]byte) []byte {
	first := sha256.Sum256(bytes.Join(parts, nil))
	second := sha256.Sum256(first[:])
	return second[:]
}

func le32(value uint32) []byte { return binary.LittleEndian.AppendUint32(nil, value) }
func le64(value uint64) []byte { return binary.LittleEndian.AppendUint64(nil, value) }

func TestRefundRawAndDigestVector(t *testing.T) {
	display, _ := hex.DecodeString(refundVectorTxID)
	wireTxID := make([]byte, len(display))
	for i := range display {
		wireTxID[i] = display[len(display)-1-i]
	}
	channel, _ := hex.DecodeString(refundVectorChannel)
	payer, _ := hex.DecodeString(refundVectorPayer)
	outpoint := bytes.Join([][]byte{wireTxID, le32(2)}, nil)
	output := bytes.Join([][]byte{le64(9_900), {byte(len(payer))}, payer}, nil)
	raw := bytes.Join([][]byte{le32(1), {1}, outpoint, {0}, le32(0xfffffffe), {1}, output, le32(850_123)}, nil)
	preimage := bytes.Join([][]byte{
		le32(1), doubleSHA256(outpoint), doubleSHA256(le32(0xfffffffe)), outpoint,
		{byte(len(channel))}, channel, le64(10_000), le32(0xfffffffe),
		doubleSHA256(output), le32(850_123), le32(0x41),
	}, nil)
	if hex.EncodeToString(raw) != refundVectorRaw || hex.EncodeToString(preimage) != refundVectorPreimage ||
		hex.EncodeToString(doubleSHA256(preimage)) != refundVectorDigest {
		t.Fatal("hand-assembled refund disagrees with the external vector")
	}

	built, err := BuildRefund(refundVectorTxID, 2, 10_000, 100, 850_123, script.NewFromBytes(channel), script.NewFromBytes(payer))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := refundFor(&Record{
		PayerKey: refundVectorP, NodeKey: refundVectorN, DepositTxID: refundVectorTxID,
		DepositVout: 2, DepositValue: 10_000, Fee: 100, RefundLockTime: 850_123,
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, refund := range map[string]*transaction.Transaction{"BuildRefund": built, "refundFor": stored} {
		if got := refund.Hex(); got != refundVectorRaw {
			t.Fatalf("%s raw = %s, want %s", name, got, refundVectorRaw)
		}
		gotPreimage, err := refund.CalcInputPreimage(0, sighash.Flag(0x41))
		if err != nil || hex.EncodeToString(gotPreimage) != refundVectorPreimage {
			t.Fatalf("%s 0x41 preimage = %x, %v; want %s", name, gotPreimage, err, refundVectorPreimage)
		}
		digest, err := SignatureHashFor(refund)
		if err != nil || hex.EncodeToString(digest) != refundVectorDigest {
			t.Fatalf("%s node signing digest = %x, %v; want %s", name, digest, err, refundVectorDigest)
		}
	}
}
