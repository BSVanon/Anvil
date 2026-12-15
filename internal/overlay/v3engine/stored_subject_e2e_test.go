package v3engine

import (
	"context"
	"encoding/hex"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type storedSubjectLookup struct {
	recordingLookup
	outpoint *transaction.Outpoint
}

func (s storedSubjectLookup) Lookup(context.Context, *lookup.LookupQuestion) (*lookup.LookupAnswer, error) {
	return &lookup.LookupAnswer{
		Type:     lookup.AnswerTypeFormula,
		Formulas: []lookup.LookupFormula{{Outpoint: s.outpoint}},
	}, nil
}

func TestStoredSubjectFlowsThroughEngineConsumers(t *testing.T) {
	fixture := newStallingEngine(t)
	offer := overlaytest.SpendingTx(t, offerOutputs(t, 1_000)...)
	extra := overlaytest.SpendingTx(t, offerOutputs(t, 2_000)...)
	multi := overlaytest.MergeIndependentBEEF(t, offer, extra)
	if err := fixture.store.InsertOutputs(t.Context(), commitDeclaredTopic, offer.TxID(), []uint32{0}, nil, multi, nil); err != nil {
		t.Fatalf("insert multi-leaf offer: %v", err)
	}
	// Model a pre-fix blob: its unrelated transaction was deliberately
	// serialized last even though the key and stored output belong to offer.
	multi.NewestTxID = extra.TxID()
	oldBlob, err := multi.Bytes()
	if err != nil {
		t.Fatalf("serialize old blob: %v", err)
	}
	if err := fixture.storageDB.Put(storedBEEFKey(offer), oldBlob, nil); err != nil {
		t.Fatalf("put old blob: %v", err)
	}

	op := &transaction.Outpoint{Txid: *offer.TxID(), Index: 0}
	const service = "ls_stored_subject"
	fixture.eng.RegisterLookupService(service, storedSubjectLookup{
		recordingLookup: recordingLookup{seen: recorder{}},
		outpoint:        op,
	})
	answer, err := fixture.eng.Lookup(t.Context(), &lookup.LookupQuestion{Service: service})
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if len(answer.Outputs) != 1 {
		t.Fatalf("lookup outputs = %d, want 1", len(answer.Outputs))
	}
	assertAtomicGraph(t, answer.Outputs[0].Beef, offer, extra)

	node, err := fixture.eng.ProvideForeignGASPNode(t.Context(), op, op, commitDeclaredTopic)
	if err != nil {
		t.Fatalf("provide foreign GASP node: %v", err)
	}
	raw, err := hex.DecodeString(node.RawTx)
	if err != nil {
		t.Fatalf("decode GASP transaction: %v", err)
	}
	nodeTx, err := transaction.NewTransactionFromBytes(raw)
	if err != nil {
		t.Fatalf("parse GASP transaction: %v", err)
	}
	if nodeTx == nil || !nodeTx.TxID().IsEqual(offer.TxID()) {
		t.Fatalf("GASP node transaction = %v, want offer %s", nodeTx, offer.TxID())
	}

	child := transaction.NewTransaction()
	child.AddInputFromTx(offer, 0, nil)
	child.Inputs[0].UnlockingScript = &script.Script{}
	for _, output := range offerOutputs(t, 500) {
		child.AddOutput(output)
	}
	steak, err := Submit(t.Context(), fixture.eng, overlay.TaggedBEEF{
		Beef:   encodeFixtureBEEF(t, child, true),
		Topics: []string{commitDeclaredTopic},
	}, engine.SubmitModeCurrent, nil)
	if err != nil {
		t.Fatalf("submit child: %v", err)
	}
	if admit := steak[commitDeclaredTopic]; admit == nil || len(admit.OutputsToAdmit) != 1 || admit.OutputsToAdmit[0] != 0 {
		t.Fatalf("child admission = %+v, want output 0", admit)
	}
	childBlob, err := fixture.storageDB.Get(storedBEEFKey(child), nil)
	if err != nil {
		t.Fatalf("load child stored BEEF: %v", err)
	}
	storedChild, err := transaction.NewBeefFromBytes(childBlob)
	if err != nil {
		t.Fatalf("parse child stored BEEF: %v", err)
	}
	if storedChild.FindTransactionByHash(child.TxID()) == nil || storedChild.FindTransactionByHash(offer.TxID()) == nil {
		t.Fatal("child stored BEEF omitted child or offer graph")
	}
	if storedChild.FindTransactionByHash(extra.TxID()) != nil {
		t.Fatal("child stored BEEF merged the unrelated extra graph")
	}
}

func storedBEEFKey(tx *transaction.Transaction) []byte {
	return []byte("beef3:" + tx.TxID().String())
}

func assertAtomicGraph(t *testing.T, blob []byte, subject, unrelated *transaction.Transaction) {
	t.Helper()
	beef, gotSubject, err := transaction.NewBeefFromAtomicBytes(blob)
	if err != nil {
		t.Fatalf("parse Atomic BEEF: %v", err)
	}
	if !gotSubject.IsEqual(subject.TxID()) || beef.FindTransactionByHash(subject.TxID()) == nil {
		t.Fatalf("Atomic BEEF subject = %s, want %s", gotSubject, subject.TxID())
	}
	if beef.FindTransactionByHash(unrelated.TxID()) != nil {
		t.Fatalf("Atomic BEEF retained unrelated transaction %s", unrelated.TxID())
	}
}
