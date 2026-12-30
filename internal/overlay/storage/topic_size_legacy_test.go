package storage

import (
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-sdk/transaction"
)

func stripCharges(t *testing.T, s *Storage, topic string, txs ...*transaction.Transaction) {
	t.Helper()
	for _, tx := range txs {
		for vout := range tx.Outputs {
			op := &transaction.Outpoint{Txid: *tx.TxID(), Index: uint32(vout)}
			rec, err := s.loadRecord(op, &topic)
			if err != nil {
				t.Fatal(err)
			}
			rec.Bytes = nil
			body, err := encodeRecord(rec)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.db.Put(outputKey(topic, op), body, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func storedBeefLen(t *testing.T, s *Storage, tx *transaction.Transaction) uint64 {
	t.Helper()
	body, err := s.db.Get(beefKey(tx.TxID()), nil)
	if err != nil {
		t.Fatal(err)
	}
	return uint64(len(body))
}

func TestTopicSizeChargesAboutOneBeefPerTransaction(t *testing.T) {
	s, _ := newStore(t)
	mustRebuild(t, s, topicA)
	const outputs = 40
	beef, tx := sizedBeef(t, 7, outputs)
	vouts := make([]uint32, outputs)
	for i := range vouts {
		vouts[i] = uint32(i)
	}
	if err := s.InsertOutputs(ctxBg(), topicA, tx.TxID(), vouts, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	whole := storedBeefLen(t, s, tx)
	got := mustTopicSize(t, s, topicA)
	if got.Outputs != outputs || got.Bytes < whole || got.Bytes >= whole+outputs {
		t.Fatalf("size=%+v, want %d outputs and between %d and %d bytes", got, outputs, whole, whole+outputs-1)
	}
	// A repeat of the same outputs adds nothing.
	if err := s.InsertOutputs(ctxBg(), topicA, tx.TxID(), vouts, nil, beef, nil); !errors.Is(err, ErrAppliedInFlight) {
		t.Fatalf("repeat insert = %v, want the applied fence", err)
	}
	if again := mustTopicSize(t, s, topicA); again != got {
		t.Fatalf("a repeat insert changed the size: %+v -> %+v", got, again)
	}
}

func TestTopicSizeLegacyRecordsShareOneBeefAndDeleteStaysConsistent(t *testing.T) {
	s, _ := newStore(t)
	beef, tx := sizedBeef(t, 11, 5)
	if err := s.InsertOutputs(ctxBg(), topicA, tx.TxID(), []uint32{0, 1, 2, 3, 4}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	other, otherTx := sizedBeef(t, 12, 1)
	if err := s.InsertOutputs(ctxBg(), topicA, otherTx.TxID(), []uint32{0}, nil, other, nil); err != nil {
		t.Fatal(err)
	}
	stripCharges(t, s, topicA, tx, otherTx)
	rebuilt := mustRebuild(t, s, topicA)
	whole := storedBeefLen(t, s, tx) + storedBeefLen(t, s, otherTx)
	if rebuilt.Outputs != 6 || rebuilt.Bytes < whole || rebuilt.Bytes >= whole+5 {
		t.Fatalf("legacy rebuild=%+v, want 6 outputs and about %d bytes", rebuilt, whole)
	}
	// The shares were written back: a rebuild no longer reads any BEEF.
	for _, item := range []*transaction.Transaction{tx, otherTx} {
		if err := s.db.Delete(beefKey(item.TxID()), nil); err != nil {
			t.Fatal(err)
		}
	}
	if again := mustRebuild(t, s, topicA); again != rebuilt {
		t.Fatalf("second rebuild %+v != first %+v", again, rebuilt)
	}
	if err := s.DeleteOutput(ctxBg(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 2}, topicA); err != nil {
		t.Fatal(err)
	}
	kept := mustTopicSize(t, s, topicA)
	if kept.Outputs != 5 || kept.Bytes >= rebuilt.Bytes {
		t.Fatalf("after delete kept=%+v, before=%+v", kept, rebuilt)
	}
	if again := mustRebuild(t, s, topicA); again != kept {
		t.Fatalf("rebuild %+v != kept %+v", again, kept)
	}
}

func TestTopicSizeLegacyRecordsRechargeOnUpdateTransactionBEEF(t *testing.T) {
	s, _ := newStore(t)
	mustRebuild(t, s, topicA)
	beef, tx := sizedBeef(t, 21, 4)
	if err := s.InsertOutputs(ctxBg(), topicA, tx.TxID(), []uint32{0, 1, 2, 3}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	stripCharges(t, s, topicA, tx)
	before := mustTopicSize(t, s, topicA)
	smaller, _ := sizedBeef(t, 21, 1)
	smallerBytes, err := storableBeefBytes(smaller)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateTransactionBEEF(ctxBg(), tx.TxID(), smaller); err != nil {
		t.Fatal(err)
	}
	after := mustTopicSize(t, s, topicA)
	if after.Outputs != before.Outputs || after.Bytes != uint64(len(smallerBytes)) || after.Bytes >= before.Bytes {
		t.Fatalf("BEEF shrink did not recharge: %+v -> %+v, BEEF=%d", before, after, len(smallerBytes))
	}
	if rebuilt := mustRebuild(t, s, topicA); rebuilt != after {
		t.Fatalf("rebuild %+v != live %+v", rebuilt, after)
	}
	if err := s.DeleteOutput(ctxBg(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}, topicA); err != nil {
		t.Fatal(err)
	}
	kept := mustTopicSize(t, s, topicA)
	if again := mustRebuild(t, s, topicA); again != kept || kept.Outputs != 3 {
		t.Fatalf("rebuild %+v != kept %+v", again, kept)
	}
}
