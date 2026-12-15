package storage

import (
	"bytes"
	"math/rand"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/beefnorm/beefnormtest"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func storedSubjectFixture(t *testing.T) (*transaction.Beef, *transaction.Transaction, *transaction.Transaction) {
	t.Helper()
	lock := script.Script{script.OpTRUE}
	offer := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &lock, Satoshis: 1_000})
	extra := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &lock, Satoshis: 2_000})
	return overlaytest.MergeIndependentBEEF(t, offer, extra), offer, extra
}

func TestStoredBEEFAlwaysReadsWithOutputTransactionAsSubject(t *testing.T) {
	store, db := newStore(t)
	beef, offer, extra := storedSubjectFixture(t)
	wantLength, err := StorableBEEFBytes(beef, nil)
	if err != nil {
		t.Fatalf("measure old stored form: %v", err)
	}
	if err := store.InsertOutputs(ctxBg(), topicA, offer.TxID(), []uint32{0}, nil, beef, nil); err != nil {
		t.Fatalf("insert offer: %v", err)
	}
	stored, err := db.Get(beefKey(offer.TxID()), nil)
	if err != nil {
		t.Fatalf("load stored bytes: %v", err)
	}
	if len(stored) != len(wantLength) {
		t.Fatalf("stored length = %d, old charge length = %d", len(stored), len(wantLength))
	}
	raw, err := transaction.NewBeefFromBytes(stored)
	if err != nil {
		t.Fatalf("parse stored bytes: %v", err)
	}
	if raw.NewestTxID == nil || !raw.NewestTxID.IsEqual(offer.TxID()) {
		t.Fatalf("stored subject = %v, want offer %s", raw.NewestTxID, offer.TxID())
	}

	op := &transaction.Outpoint{Txid: *offer.TxID(), Index: 0}
	tracker := beefnormtest.Tracker{overlaytest.FundingHeight: overlaytest.FundingTx().TxID()}
	for i := 0; i < 200; i++ {
		out, err := store.FindOutput(ctxBg(), op, nil, nil, true)
		if err != nil {
			t.Fatalf("read %d: %v", i, err)
		}
		if out.Beef == nil || out.Beef.NewestTxID == nil || !out.Beef.NewestTxID.IsEqual(offer.TxID()) {
			if out.Beef == nil {
				t.Fatalf("read %d returned no BEEF", i)
			}
			t.Fatalf("read %d subject = %v, want offer %s", i, out.Beef.NewestTxID, offer.TxID())
		}
		if out.Beef.FindTransactionByHash(offer.TxID()) == nil {
			t.Fatalf("read %d omitted offer %s", i, offer.TxID())
		}
		if out.Beef.FindTransactionByHash(extra.TxID()) != nil {
			t.Fatalf("read %d retained unrelated extra %s", i, extra.TxID())
		}
		if ok, err := out.Beef.Verify(ctxBg(), tracker, false); !ok || err != nil {
			t.Fatalf("read %d does not verify as offer graph: ok=%v err=%v", i, ok, err)
		}
	}
}

func TestOldStoredBEEFReadsWithKeyedSubject(t *testing.T) {
	store, db := newStore(t)
	beef, offer, extra := storedSubjectFixture(t)
	if err := store.InsertOutputs(ctxBg(), topicA, offer.TxID(), []uint32{0}, nil, nil, nil); err != nil {
		t.Fatalf("insert output record: %v", err)
	}
	beef.NewestTxID = extra.TxID()
	oldBlob, err := beef.Bytes()
	if err != nil {
		t.Fatalf("serialize old blob: %v", err)
	}
	if err := db.Put(beefKey(offer.TxID()), oldBlob, nil); err != nil {
		t.Fatalf("put old blob: %v", err)
	}

	out, err := store.FindOutput(ctxBg(), &transaction.Outpoint{Txid: *offer.TxID()}, nil, nil, true)
	if err != nil {
		t.Fatalf("read old blob: %v", err)
	}
	assertStoredSubjectGraph(t, out.Beef, offer, extra)
}

func TestStoredBEEFMissingKeyedTransactionFallsBackToParse(t *testing.T) {
	store, db := newStore(t)
	_, _, extra := storedSubjectFixture(t)
	keyed := chainhash.DoubleHashH([]byte("key absent from stored BEEF"))
	if err := store.InsertOutputs(ctxBg(), topicA, &keyed, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatalf("insert output record: %v", err)
	}
	onlyExtra := overlaytest.MergeIndependentBEEF(t, extra)
	onlyExtra.NewestTxID = extra.TxID()
	blob, err := onlyExtra.Bytes()
	if err != nil {
		t.Fatalf("serialize fallback blob: %v", err)
	}
	want, err := beefnorm.Parse(blob)
	if err != nil {
		t.Fatalf("parse fallback baseline: %v", err)
	}
	if err := db.Put(beefKey(&keyed), blob, nil); err != nil {
		t.Fatalf("put fallback blob: %v", err)
	}

	out, err := store.FindOutput(ctxBg(), &transaction.Outpoint{Txid: keyed}, nil, nil, true)
	if err != nil {
		t.Fatalf("read fallback blob: %v", err)
	}
	gotBytes, gotErr := out.Beef.Bytes()
	wantBytes, wantErr := want.Beef.Bytes()
	if gotErr != nil || wantErr != nil || !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("fallback changed Parse behavior: gotErr=%v wantErr=%v", gotErr, wantErr)
	}
}

func TestSubjectLastSerializationKeepsChargedLength(t *testing.T) {
	rng := rand.New(rand.NewSource(397)) //nolint:gosec // deterministic test generation
	lock := script.Script{script.OpTRUE}
	for i := 0; i < 100; i++ {
		count := 1
		if i > 0 {
			count = 2 + rng.Intn(5)
		}
		txs := make([]*transaction.Transaction, count)
		for j := range txs {
			sats := uint64(1 + i*10 + j) //nolint:gosec // bounded non-negative test indexes
			txs[j] = overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &lock, Satoshis: sats})
		}
		beef := overlaytest.MergeIndependentBEEF(t, txs...)
		baseline, err := StorableBEEFBytes(beef, nil)
		if err != nil {
			t.Fatalf("case %d baseline: %v", i, err)
		}
		subject := txs[rng.Intn(len(txs))].TxID()
		keyed, err := StorableBEEFBytes(beef, subject)
		if err != nil {
			t.Fatalf("case %d subject form: %v", i, err)
		}
		if len(keyed) != len(baseline) {
			t.Fatalf("case %d length = %d, old charge = %d", i, len(keyed), len(baseline))
		}
	}
}

func TestProofUpdateKeepsStoredSubjectLast(t *testing.T) {
	store, db := newStore(t)
	beef, offer, extra := storedSubjectFixture(t)
	if err := store.InsertOutputs(ctxBg(), topicA, offer.TxID(), []uint32{0}, nil, beef, nil); err != nil {
		t.Fatalf("insert offer: %v", err)
	}
	offer.MerklePath = soleTxBUMP(offer, 99)
	updated := overlaytest.MergeIndependentBEEF(t, offer, extra)
	if err := store.UpdateTransactionBEEF(ctxBg(), offer.TxID(), updated); err != nil {
		t.Fatalf("proof update: %v", err)
	}
	blob, err := db.Get(beefKey(offer.TxID()), nil)
	if err != nil {
		t.Fatalf("load updated blob: %v", err)
	}
	raw, err := transaction.NewBeefFromBytes(blob)
	if err != nil {
		t.Fatalf("parse updated blob: %v", err)
	}
	if raw.NewestTxID == nil || !raw.NewestTxID.IsEqual(offer.TxID()) {
		t.Fatalf("updated subject = %v, want offer %s", raw.NewestTxID, offer.TxID())
	}
	out, err := store.FindOutput(ctxBg(), &transaction.Outpoint{Txid: *offer.TxID()}, nil, nil, true)
	if err != nil {
		t.Fatalf("read updated blob: %v", err)
	}
	assertStoredSubjectGraph(t, out.Beef, offer, extra)
	tracker := beefnormtest.Tracker{99: offer.TxID()}
	if ok, err := out.Beef.Verify(ctxBg(), tracker, false); !ok || err != nil {
		t.Fatalf("updated offer graph does not verify: ok=%v err=%v", ok, err)
	}
}

func TestAncillaryStoredBEEFUsesAncillaryKeyAsSubject(t *testing.T) {
	store, db := newStore(t)
	lock := script.Script{script.OpTRUE}
	main := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &lock, Satoshis: 3_000})
	ancillary := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &lock, Satoshis: 4_000})
	unrelated := overlaytest.SpendingTx(t, &transaction.TransactionOutput{LockingScript: &lock, Satoshis: 5_000})
	if err := store.InsertOutputs(ctxBg(), topicA, main.TxID(), []uint32{0}, nil, overlaytest.MergeIndependentBEEF(t, main), nil); err != nil {
		t.Fatalf("insert main: %v", err)
	}
	old := overlaytest.MergeIndependentBEEF(t, ancillary, unrelated)
	old.NewestTxID = unrelated.TxID()
	blob, err := old.Bytes()
	if err != nil {
		t.Fatalf("serialize ancillary: %v", err)
	}
	if err := db.Put(beefKey(ancillary.TxID()), blob, nil); err != nil {
		t.Fatalf("put ancillary: %v", err)
	}
	out, err := store.FindOutput(ctxBg(), &transaction.Outpoint{Txid: *main.TxID()}, nil, nil, true)
	if err != nil {
		t.Fatalf("find main: %v", err)
	}
	out.AncillaryTxids = []*chainhash.Hash{ancillary.TxID()}
	if err := store.LoadAncillaryBeef(ctxBg(), out); err != nil {
		t.Fatalf("load ancillary: %v", err)
	}
	if out.Beef.FindTransactionByHash(ancillary.TxID()) == nil {
		t.Fatal("keyed ancillary transaction was not merged")
	}
	if out.Beef.FindTransactionByHash(unrelated.TxID()) != nil {
		t.Fatal("unrelated implicit subject was merged")
	}
}

func assertStoredSubjectGraph(t *testing.T, beef *transaction.Beef, subject, unrelated *transaction.Transaction) {
	t.Helper()
	if beef == nil {
		t.Fatal("stored graph is nil")
	}
	if beef.NewestTxID == nil || !beef.NewestTxID.IsEqual(subject.TxID()) {
		t.Fatalf("subject = %v, want %s", beef.NewestTxID, subject.TxID())
	}
	if beef.FindTransactionByHash(subject.TxID()) == nil {
		t.Fatalf("subject transaction %s missing", subject.TxID())
	}
	if beef.FindTransactionByHash(unrelated.TxID()) != nil {
		t.Fatalf("unrelated transaction %s retained", unrelated.TxID())
	}
}
