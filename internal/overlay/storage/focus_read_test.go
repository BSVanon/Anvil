package storage

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefnorm"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func focusSnapshot(t *testing.T, db *leveldb.DB) *leveldb.Snapshot {
	t.Helper()
	view, err := db.GetSnapshot()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(view.Release)
	return view
}

func requireFocus(t *testing.T, view FocusView, op *transaction.Outpoint, opts FocusOptions, want FocusClass) Focus {
	t.Helper()
	got, err := ReadFocusView(view, topicA, op, opts)
	if err != nil || got.Class != want {
		t.Fatalf("focus = %+v, %v, want class %v", got, err, want)
	}
	if (got.Tx != nil) != (want == Live && opts.WithTx) {
		t.Fatalf("unexpected transaction presence for class %v and options %+v", want, opts)
	}
	return got
}

func TestReadFocusViewSnapshot(t *testing.T) {
	store, db := newStore(t)
	beef, tx, _ := storedSubjectFixture(t)
	op := &transaction.Outpoint{Txid: *tx.TxID()}
	consumed := makeOutpoint(12, 1)
	before := focusSnapshot(t, db)
	if err := store.InsertOutputs(ingress(provenance.IngressMember), topicA, &op.Txid, []uint32{0}, []*transaction.Outpoint{consumed}, beef, nil); err != nil {
		t.Fatal(err)
	}
	after := focusSnapshot(t, db)
	opts := FocusOptions{Public: true, WithTx: true, MaxBEEF: 4096}
	requireFocus(t, before, op, opts, Absent)
	requireFocus(t, after, op, opts, Protected)
	opts.Public = false
	focus := requireFocus(t, after, op, opts, Live)
	if *focus.Tx.TxID() != op.Txid {
		t.Fatal("focus returned a different transaction")
	}

	topic := topicA
	if _, err := store.FindOutput(publicRequest(), op, &topic, nil, true); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("public FindOutput = %v, want not found", err)
	}
	out, err := store.FindOutput(ctxBg(), op, &topic, nil, true)
	if err != nil || out == nil || out.Beef == nil || out.Beef.FindTransactionByHash(&op.Txid) == nil ||
		len(out.OutputsConsumed) != 1 || *out.OutputsConsumed[0] != *consumed {
		t.Fatalf("internal FindOutput lost hydration: %+v, %v", out, err)
	}
}

// The snapshot hook traces every point read and fails on any iterator,
// including a scan of the consumer index.
type focusReadTrace struct {
	*leveldb.Snapshot
	t     *testing.T
	reads []string
}

func (v *focusReadTrace) Get(key []byte, ro *opt.ReadOptions) ([]byte, error) {
	v.reads = append(v.reads, "Get "+string(key))
	return v.Snapshot.Get(key, ro)
}

func (v *focusReadTrace) Has(key []byte, ro *opt.ReadOptions) (bool, error) {
	v.reads = append(v.reads, "Has "+string(key))
	return v.Snapshot.Has(key, ro)
}

func (v *focusReadTrace) NewIterator(*util.Range, *opt.ReadOptions) iterator.Iterator {
	v.t.Fatal("focus attempted an iterator")
	return nil
}

func TestReadFocusViewClassesAndShape(t *testing.T) {
	beef, tx, _ := storedSubjectFixture(t)
	valid, err := StorableBEEFBytes(beef, tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	op := transaction.Outpoint{Txid: *tx.TxID()}
	wrong := transaction.Outpoint{Txid: *makeHash(0x8f)}
	readOptions := FocusOptions{Public: true, WithTx: true, MaxBEEF: len(valid)}
	metadataOnly := FocusOptions{Public: true}
	privateRead := FocusOptions{WithTx: true, MaxBEEF: len(valid)}
	for _, tc := range []struct {
		name       string
		op         transaction.Outpoint
		primary    string
		marker     bool
		blob       []byte
		options    FocusOptions
		class      FocusClass
		getPrimary bool
		getBEEF    bool
	}{
		{"protected before decode", op, "{", true, valid, readOptions, Protected, false, false},
		{"absent", op, "", false, valid, readOptions, Absent, true, false},
		{"unreadable without index zero", op, fmt.Sprintf(`{"txid":%q,"topic":%q}`, op.Txid.String(), topicA), false, valid, readOptions, Unreadable, true, false},
		{"unreadable protected primary on internal read", op, "{", true, valid, privateRead, Unreadable, true, false},
		{"spent before BEEF", op, "spent", false, []byte{1}, readOptions, Spent, true, false},
		{"missing BEEF", op, "live", false, nil, readOptions, CorruptBEEF, true, true},
		{"invalid BEEF", op, "live", false, []byte{1}, readOptions, CorruptBEEF, true, true},
		{"missing transaction", wrong, "live", false, valid, readOptions, CorruptBEEF, true, true},
		{"vout out of range", transaction.Outpoint{Txid: op.Txid, Index: uint32(len(tx.Outputs))}, "live", false, valid, readOptions, CorruptBEEF, true, true},
		{"live without transaction", op, "live", false, nil, metadataOnly, Live, true, false},
		{"live with transaction at the cap", op, "live", false, valid, readOptions, Live, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, db := newStore(t)
			pk, bk, mk := outputKey(topicA, &tc.op), beefKey(&tc.op.Txid), protectedKey(topicA, &tc.op)
			batch := new(leveldb.Batch)
			switch tc.primary {
			case "live", "spent":
				body, err := encodeRecord(&record{TxidHex: tc.op.Txid.String(), Index: tc.op.Index, Topic: topicA, Spent: tc.primary == "spent"})
				if err != nil {
					t.Fatal(err)
				}
				batch.Put(pk, body)
			case "":
			default:
				batch.Put(pk, []byte(tc.primary))
			}
			if tc.marker {
				batch.Put(mk, nil)
			}
			if tc.blob != nil {
				batch.Put(bk, tc.blob)
			}
			if err := db.Write(batch, nil); err != nil {
				t.Fatal(err)
			}
			view := &focusReadTrace{Snapshot: focusSnapshot(t, db), t: t}
			requireFocus(t, view, &tc.op, tc.options, tc.class)
			var want []string
			if tc.options.Public {
				want = append(want, "Has "+string(mk))
			}
			if tc.getPrimary {
				want = append(want, "Get "+string(pk))
			}
			if tc.getBEEF {
				want = append(want, "Get "+string(bk))
			}
			if !slices.Equal(view.reads, want) {
				t.Fatalf("point reads = %q, want %q", view.reads, want)
			}
		})
	}
}

func TestReadFocusViewBlobCap(t *testing.T) {
	store, db := newStore(t)
	beef, tx, _ := storedSubjectFixture(t)
	op := &transaction.Outpoint{Txid: *tx.TxID()}
	if err := store.InsertOutputs(ctxBg(), topicA, &op.Txid, []uint32{0}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	blob, err := db.Get(beefKey(&op.Txid), nil)
	if err != nil {
		t.Fatal(err)
	}
	parse := beefnormParseSubject
	calls := 0
	beefnormParseSubject = func(blob []byte, subject chainhash.Hash) (*beefnorm.BEEF, error) {
		calls++
		return parse(blob, subject)
	}
	t.Cleanup(func() { beefnormParseSubject = parse })
	view := &focusReadTrace{Snapshot: focusSnapshot(t, db), t: t}
	requireFocus(t, view, op, FocusOptions{WithTx: true, MaxBEEF: len(blob) - 1}, TooLarge)
	if calls != 0 || !slices.Equal(view.reads, []string{"Get " + string(outputKey(topicA, op)), "Get " + string(beefKey(&op.Txid))}) {
		t.Fatalf("oversize read made %d normalizer calls and point reads %q", calls, view.reads)
	}
	requireFocus(t, view, op, FocusOptions{WithTx: true, MaxBEEF: len(blob)}, Live)
	if calls != 1 {
		t.Fatalf("in-range control made %d normalizer calls, want 1", calls)
	}
}
