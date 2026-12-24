package v3engine

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/topics"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func uhrpLookupCount(t *testing.T, eng *engine.Engine, hashHex string) int {
	t.Helper()
	q, _ := json.Marshal(topics.UHRPLookupQuery{ContentHash: hashHex})
	answer, err := eng.Lookup(context.Background(), &lookup.LookupQuestion{Service: topics.UHRPLookupServiceName, Query: q})
	if err != nil {
		t.Fatalf("Lookup: %v", err)
	}
	return len(answer.Outputs)
}

// The refusal is a per-node filter on direct submits only. On a node with
// overlay.uhrp_legacy_admit = false a current submit of a legacy advert admits
// nothing, but the same kind of advert delivered through the real GASP
// finalize path (a historical submit) is admitted and served: GASP carries
// legacy adverts in from peers that admit them. docs/API_REFERENCE.md says so.
func TestGASPFinalizeAdmitsLegacyUHRPUnderRefuse(t *testing.T) {
	eng, _ := newTestEngineWith(t, refuseLegacyUHRP)
	direct := buildUHRPTaggedBEEF(t, "1111111111111111111111111111111111111111111111111111111111111111", "https://example.test/direct", "image/png", true)
	steak, err := Submit(context.Background(), eng, direct, engine.SubmitModeCurrent, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := steak[topics.UHRPTopicName]; got != nil && len(got.OutputsToAdmit) != 0 {
		t.Fatalf("the direct submit must be refused, admitted %v", got.OutputsToAdmit)
	}

	const viaGASP = "2222222222222222222222222222222222222222222222222222222222222222"
	tagged := buildUHRPTaggedBEEF(t, viaGASP, "https://example.test/gasp", "image/png", true)
	_, tx, _, err := transaction.ParseBeef(tagged.Beef)
	if err != nil || tx == nil || len(tx.Inputs) != 1 || tx.Inputs[0].SourceTransaction == nil || tx.Inputs[0].SourceTransaction.MerklePath == nil {
		t.Fatalf("fixture shape: %v", err)
	}
	funding := tx.Inputs[0].SourceTransaction
	root := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	proof := funding.MerklePath.Hex()
	storage := NewGASPStorage(topics.UHRPTopicName, eng, nil)
	for _, node := range []*gasp.Node{
		{GraphID: root, RawTx: tx.Hex(), OutputIndex: 0},
		{GraphID: root, RawTx: funding.Hex(), OutputIndex: tx.Inputs[0].SourceTxOutIndex, Proof: &proof},
	} {
		if err := storage.AppendToGraph(context.Background(), node, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := storage.FinalizeGraph(context.Background(), root); err != nil {
		t.Fatalf("FinalizeGraph: %v", err)
	}
	if n := uhrpLookupCount(t, eng, viaGASP); n != 1 {
		t.Fatalf("a legacy advert delivered by GASP must be admitted under refuse, got %d outputs", n)
	}
	if n := uhrpLookupCount(t, eng, "1111111111111111111111111111111111111111111111111111111111111111"); n != 0 {
		t.Fatalf("the refused direct submit must not resolve, got %d outputs", n)
	}
}
