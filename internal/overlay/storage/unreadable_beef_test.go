package storage

import (
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// Row 926a: a stored BEEF a read cannot decode is counted, once per
// transaction, so the operator can see storage that looks healthy but fails
// reads. A readable store counts none.
func TestUnreadableBEEFIsCounted(t *testing.T) {
	s, db := newStore(t)
	bad := makeHash(0x77)
	if err := s.InsertOutputs(ctxBg(), topicA, bad, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatalf("insert outputs: %v", err)
	}
	if err := db.Put(beefKey(bad), malformedBEEFBumpIndex(), nil); err != nil {
		t.Fatalf("put corrupt beef: %v", err)
	}
	if got := s.UnreadableBEEF(); got != 0 {
		t.Fatalf("before any read, UnreadableBEEF = %d, want 0", got)
	}
	topic := topicA
	for i := 0; i < 3; i++ {
		if _, err := s.FindOutput(ctxBg(), &transaction.Outpoint{Txid: *bad, Index: 0}, &topic, nil, true); err != nil {
			t.Fatalf("find output: %v", err)
		}
	}
	if got := s.UnreadableBEEF(); got != 1 {
		t.Fatalf("after three reads of one corrupt BEEF, UnreadableBEEF = %d, want 1", got)
	}
}

func TestUnreadableBEEFCountsAncillaryLoad(t *testing.T) {
	s, db := newStore(t)
	bad := makeHash(0x78)
	if err := s.InsertOutputs(ctxBg(), topicA, bad, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatalf("insert outputs: %v", err)
	}
	if err := db.Put(beefKey(bad), malformedBEEFBumpIndex(), nil); err != nil {
		t.Fatalf("put corrupt beef: %v", err)
	}
	out := &engine.Output{Topic: topicA, Outpoint: transaction.Outpoint{Txid: *bad, Index: 0}}
	if err := s.LoadAncillaryBeef(ctxBg(), out); err == nil {
		t.Fatal("LoadAncillaryBeef accepted a corrupt BEEF")
	}
	if got := s.UnreadableBEEF(); got != 1 {
		t.Fatalf("UnreadableBEEF = %d, want 1", got)
	}
}
