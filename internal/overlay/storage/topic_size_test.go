package storage

import (
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func sizedBeef(t *testing.T, lock uint32, outputs int) (*transaction.Beef, *transaction.Transaction) {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.LockTime = lock
	for i := 0; i < outputs; i++ {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: script.NewFromBytes([]byte{0x51})})
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatalf("beef: %v", err)
	}
	return beef, tx
}

func mustTopicSize(t *testing.T, s *Storage, topic string) TopicSize {
	t.Helper()
	size, ok, err := s.TopicStoredSize(topic)
	if err != nil || !ok {
		t.Fatalf("TopicStoredSize ok=%v err=%v", ok, err)
	}
	return size
}

func mustRebuild(t *testing.T, s *Storage, topic string) TopicSize {
	t.Helper()
	size, err := s.RebuildTopicSize(ctxBg(), topic)
	if err != nil {
		t.Fatal(err)
	}
	return size
}

func TestTopicSizeKeptOnWritesEqualsRebuild(t *testing.T) {
	s, _ := newStore(t)
	if _, ok, _ := s.TopicStoredSize(topicA); ok {
		t.Fatal("counter exists before it is built")
	}
	// Outputs stored before the counter exists are charged by the rebuild.
	oldBeef, oldTx := sizedBeef(t, 99, 2)
	if err := s.InsertOutputs(ctxBg(), topicA, oldTx.TxID(), []uint32{0, 1}, nil, oldBeef, nil); err != nil {
		t.Fatal(err)
	}
	if size := mustRebuild(t, s, topicA); size.Outputs != 2 || size.Bytes == 0 {
		t.Fatalf("rebuild after legacy write = %+v", size)
	}
	var txs []*transaction.Transaction
	for i := uint32(0); i < 6; i++ {
		beef, tx := sizedBeef(t, i, 2)
		txs = append(txs, tx)
		if err := s.InsertOutputs(ctxBg(), topicA, tx.TxID(), []uint32{0, 1, 1}, nil, beef, nil); err != nil {
			t.Fatal(err)
		}
		// A repeat of the same outputs adds nothing.
		if err := s.InsertOutputs(ctxBg(), topicA, tx.TxID(), []uint32{0, 1}, nil, beef, nil); !errors.Is(err, ErrAppliedInFlight) {
			t.Fatalf("repeat insert = %v, want the applied fence", err)
		}
	}
	// Another topic keeps its own counter.
	beefB, txB := sizedBeef(t, 50, 1)
	mustRebuild(t, s, topicB)
	if err := s.InsertOutputs(ctxBg(), topicB, txB.TxID(), []uint32{0}, nil, beefB, nil); err != nil {
		t.Fatal(err)
	}
	if got := mustTopicSize(t, s, topicA); got.Outputs != 14 {
		t.Fatalf("outputs after inserts = %d, want 14", got.Outputs)
	}
	// Removal paths: deletes, a spend (the record stays, so the count stays),
	// and an update of the stored BEEF (which recharges the remaining output).
	for _, vout := range []uint32{0, 1} {
		if err := s.DeleteOutput(ctxBg(), &transaction.Outpoint{Txid: *txs[0].TxID(), Index: vout}, topicA); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeleteOutput(ctxBg(), &transaction.Outpoint{Txid: *txs[1].TxID(), Index: 0}, topicA); err != nil {
		t.Fatal(err)
	}
	spender := chainhash.Hash{1}
	if err := s.MarkUTXOsAsSpent(ctxBg(), []*transaction.Outpoint{{Txid: *txs[2].TxID(), Index: 0}}, topicA, &spender); err != nil {
		t.Fatal(err)
	}
	shrunk, _ := sizedBeef(t, 3, 1)
	if err := s.UpdateTransactionBEEF(ctxBg(), txs[3].TxID(), shrunk); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ { // the second delete is a no-op that must not change the count
		if err := s.DeleteOutput(ctxBg(), &transaction.Outpoint{Txid: *txs[3].TxID(), Index: 0}, topicA); err != nil {
			t.Fatal(err)
		}
	}
	kept := mustTopicSize(t, s, topicA)
	if kept.Outputs != 10 {
		t.Fatalf("outputs after removals = %d, want 10", kept.Outputs)
	}
	if rebuilt := mustRebuild(t, s, topicA); rebuilt != kept {
		t.Fatalf("rebuilt %+v != kept %+v", rebuilt, kept)
	}
	if other := mustTopicSize(t, s, topicB); other.Outputs != 1 {
		t.Fatalf("other topic outputs = %d", other.Outputs)
	}
	if err := s.DeleteTopic(ctxBg(), topicA); err != nil {
		t.Fatal(err)
	}
	if got := mustTopicSize(t, s, topicA); got != (TopicSize{}) {
		t.Fatalf("after DeleteTopic = %+v", got)
	}
	if rebuilt := mustRebuild(t, s, topicA); rebuilt != (TopicSize{}) {
		t.Fatalf("rebuild after DeleteTopic = %+v", rebuilt)
	}
}
