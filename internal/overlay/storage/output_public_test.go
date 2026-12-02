package storage

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestMakeOutputsPublicIsSelectiveAndIdempotent(t *testing.T) {
	_, db := newStore(t)
	boot := New(db)
	if err := boot.InitializeProvenance(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	counter := &countingDatabase{database: db}
	store := newStorage(counter)
	if err := store.InitializeProvenance(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	ownTx, otherTx := makeHash(0x95), makeHash(0x96)
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, ownTx, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, otherTx, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	own := &transaction.Outpoint{Txid: *ownTx, Index: 0}
	other := &transaction.Outpoint{Txid: *otherTx, Index: 0}
	counter.reset()
	if err := store.MakeOutputsPublic(context.Background(), topicA, []*transaction.Outpoint{own}); err != nil {
		t.Fatal(err)
	}
	if len(counter.writes) != 1 {
		t.Fatalf("first reconcile writes=%v, want one batch", counter.writes)
	}
	counter.reset()
	if err := store.MakeOutputsPublic(context.Background(), topicA, []*transaction.Outpoint{own}); err != nil {
		t.Fatal(err)
	}
	if len(counter.writes) != 0 {
		t.Fatalf("second reconcile wrote batches=%v", counter.writes)
	}
	page, err := store.FindUTXOsForTopic(publicRequest(), topicA, 0, 0, false)
	if err != nil || len(page) != 1 || page[0].Outpoint != *own {
		t.Fatalf("public page=%v err=%v", outpointStrings(page), err)
	}
	if protected, _ := db.Has(protectedKey(topicA, other), nil); !protected {
		t.Fatal("unrelated protected output was changed")
	}
}
