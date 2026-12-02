package storage

import (
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/withheld"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func TestGASPPublicCounterMovesOnlyForProtectedExactRecordHidden(t *testing.T) {
	store, _ := newStore(t)
	txid := makeHash(0xb1)
	if err := store.InitializeProvenance(ctxBg(), true); err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, txid, []uint32{0, 1}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}

	before := withheld.Snapshot()["gasp_public"]
	op := &transaction.Outpoint{Txid: *txid, Index: 0}
	if _, err := store.FindOutput(publicRequest(), op, &[]string{topicA}[0], nil, false); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("protected exact read error = %v, want not found", err)
	}
	if got := withheld.Snapshot()["gasp_public"] - before; got != 1 {
		t.Fatalf("exact-read counter delta = %d, want 1", got)
	}

	before = withheld.Snapshot()["gasp_public"]
	page, err := store.FindUTXOsForTopic(publicRequest(), topicA, 0, 10, false)
	if err != nil || len(page) != 0 {
		t.Fatalf("public page = %d, %v", len(page), err)
	}
	if got := withheld.Snapshot()["gasp_public"] - before; got != 0 {
		t.Fatalf("public-index listing counter delta = %d, want 0", got)
	}
}
