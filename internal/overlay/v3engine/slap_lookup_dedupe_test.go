package v3engine

import (
	"context"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// TestShipSlapLookup_SLAPDuplicateTupleAnswersNewest is the SLAP twin of the
// SHIP duplicate test: two admitted SLAP adverts for the same (identity key,
// domain, service) are both stored, and the answer lists the newest only.
func TestShipSlapLookup_SLAPDuplicateTupleAnswersNewest(t *testing.T) {
	srv, eng, db := lookupServer(t)
	node := newAdNode(t)
	node.advertise(t, eng, overlay.ProtocolSLAP, "https://host-a.test", "ls_demo", 1)
	newest := node.advertise(t, eng, overlay.ProtocolSLAP, "https://host-a.test", "ls_demo", 2)
	node.advertise(t, eng, overlay.ProtocolSLAP, "https://host-a.test", "ls_other", 3)

	stored, err := federation.NewSLAPStorage(db).FindAll(context.Background(), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) != 3 {
		t.Fatalf("storage holds %d SLAP records, want 3 (duplicates are stored): %+v", len(stored), stored)
	}

	_, raw := postJSONLookup(t, srv.URL, "ls_slap", `"findAll"`)
	typ, outputs := decodeAnswer(t, raw)
	if typ != "output-list" || len(outputs) != 2 {
		t.Fatalf("want 2 outputs (one per tuple), got type %q with %d: %s", typ, len(outputs), raw)
	}
	seen := map[string]string{}
	for _, output := range outputs {
		tx, err := transaction.NewTransactionFromBEEF(output.Beef)
		if err != nil {
			t.Fatal(err)
		}
		seen[advertisedFields(t, output)[3]] = tx.TxID().String()
	}
	if seen["ls_demo"] != newest.TxID().String() {
		t.Fatalf("the duplicate answered %s, want the newest %s", seen["ls_demo"], newest.TxID())
	}
	if seen["ls_other"] == "" {
		t.Fatalf("the distinct tuple ls_other is missing: %v", seen)
	}
}
