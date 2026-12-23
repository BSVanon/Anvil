package storage

import (
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// minedForm rewrites every output of topic as a mined one: the record gains its
// block height and index and moves to the validated merkle key, the
// largest shape an output takes.
func minedForm(t *testing.T, db *leveldb.DB, topic string, height uint32, index uint64) {
	t.Helper()
	iter := db.NewIterator(util.BytesPrefix([]byte(prefixOutput+topic+":")), nil)
	defer iter.Release()
	for iter.Next() {
		rec, err := decodeRecord(iter.Value())
		if err != nil {
			t.Fatal(err)
		}
		op := rec.outpoint()
		if err := db.Delete(merkleIndexKey(topic, rec.MerkleState, op), nil); err != nil {
			t.Fatal(err)
		}
		rec.MerkleState, rec.BlockHeight, rec.BlockIdx = uint8(engine.MerkleStateValidated), height, index
		body, err := encodeRecord(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Put(iter.Key(), body, nil); err != nil {
			t.Fatal(err)
		}
		if err := db.Put(merkleIndexKey(topic, rec.MerkleState, op), nil, nil); err != nil {
			t.Fatal(err)
		}
	}
}

func diskPerOutput(t *testing.T, db *leveldb.DB, outputs uint64) uint64 {
	t.Helper()
	var total uint64
	for _, prefix := range []string{prefixOutput, prefixTxidIndex, prefixTopicIndex, prefixMerkleIndex, prefixPublicScore, prefixProtected, prefixConsumer} {
		iter := db.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
		for iter.Next() {
			total += uint64(len(iter.Key()) + len(iter.Value()))
		}
		iter.Release()
	}
	return total / outputs
}

// overheadForm is one shape a stored output takes on a node. provenance is
// the ingress of the output on a node whose provenance is active (named
// peers always activate it); empty leaves provenance off.
type overheadForm struct {
	name       string
	provenance provenance.Ingress
	active     bool
	mined      bool
	spent      bool // spent, and consumed by a transaction output
	large      bool // vout past a million, block index past nine million
}

var overheadForms = []overheadForm{
	{name: "inactive unmined"},
	{name: "inactive mined", mined: true},
	{name: "inactive spent and consumed, mined", mined: true, spent: true},
	{name: "protected unmined", active: true, provenance: provenance.IngressMember},
	{name: "protected mined", active: true, provenance: provenance.IngressMember, mined: true},
	{name: "public-score mined", active: true, provenance: provenance.IngressPublic, mined: true},
	{name: "protected spent and consumed, mined", active: true, provenance: provenance.IngressMember, mined: true, spent: true},
	{name: "public-score spent and consumed, mined", active: true, provenance: provenance.IngressPublic, mined: true, spent: true},
	{name: "large vout and block index", active: true, provenance: provenance.IngressPublic, mined: true, large: true},
	{name: "large vout and block index, spent and consumed", active: true, provenance: provenance.IngressPublic, mined: true, spent: true, large: true},
	{name: "large vout and block index, protected, spent and consumed", active: true, provenance: provenance.IngressMember, mined: true, spent: true, large: true},
}

// measureForm stores 50 outputs of topic in the form and returns what each
// writes beside its BEEF share: its record and every index entry.
func measureForm(t *testing.T, topic string, form overheadForm) uint64 {
	t.Helper()
	const outputs = 50
	s, db := newStore(t)
	ctx := ctxBg()
	if form.active {
		if err := s.InitializeProvenance(ctx, true); err != nil {
			t.Fatal(err)
		}
		ctx = ingress(form.provenance)
	}
	beef, tx := sizedBeef(t, 5, outputs)
	first := uint32(0)
	if form.large {
		first, beef = 1_000_000, nil
	}
	vouts := make([]uint32, outputs)
	ops := make([]*transaction.Outpoint, outputs)
	for i := range vouts {
		vouts[i] = first + uint32(i)
		ops[i] = &transaction.Outpoint{Txid: *tx.TxID(), Index: vouts[i]}
	}
	if err := s.InsertOutputs(ctx, topic, tx.TxID(), vouts, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	if form.mined {
		height, index := uint32(900000), uint64(1234)
		if form.large {
			height, index = 9_999_999, 9_999_999
		}
		minedForm(t, db, topic, height, index)
	}
	if form.spent {
		spender := makeHash(0x77)
		if err := s.MarkUTXOsAsSpent(ctxBg(), ops, topic, spender); err != nil {
			t.Fatal(err)
		}
		for _, op := range ops {
			consumer := &transaction.Outpoint{Txid: *spender, Index: 0}
			if err := s.UpdateConsumedBy(ctxBg(), op, topic, []*transaction.Outpoint{consumer}); err != nil {
				t.Fatal(err)
			}
		}
	}
	return diskPerOutput(t, db, outputs)
}

// OutputOverheadBytes must stay at or above what one stored output really
// writes beside its BEEF share, in every form an output takes on a node (with
// provenance off and on, protected and public-score, unmined and mined, spent
// and consumed, at the largest vout and block index), for a short topic name
// and for the longest a declaration may use (50 characters), so the quota's
// per-output allowance never undercounts the disk. The allowance grows with the
// name, as the disk does, and sits no further than a quarter above the largest
// form's measure.
func TestOutputOverheadCoversWhatAnOutputWrites(t *testing.T) {
	var previous uint64
	for _, length := range []int{1, 17, 33, 50} {
		topic := strings.Repeat("o", length)
		allowance := OutputOverheadBytes(topic)
		var largest uint64
		for _, form := range overheadForms {
			perOutput := measureForm(t, topic, form)
			t.Logf("topic of %2d characters, %-48s %4d bytes (allowance %d)", length, form.name, perOutput, allowance)
			if perOutput == 0 || perOutput > allowance {
				t.Errorf("topic of %d characters (%s): one stored output writes about %d bytes of records and indexes; allowance = %d", length, form.name, perOutput, allowance)
			}
			largest = max(largest, perOutput)
		}
		// The allowance is no looser than a quarter above the largest measure.
		if allowance > largest+largest/4 {
			t.Fatalf("topic of %d characters: allowance %d is far above the largest measured %d", length, allowance, largest)
		}
		if allowance <= previous {
			t.Fatalf("allowance for %d characters = %d, not above the shorter name's %d", length, allowance, previous)
		}
		previous = allowance
	}
	if !strings.HasPrefix(prefixPublicScore, "pub") || !strings.HasPrefix(prefixConsumer, "cons") {
		t.Fatal("test no longer lists the public-score and consumer key families")
	}
}

func TestTopicSizeChargedAddsTheOutputAllowanceAndSaturates(t *testing.T) {
	const topic = "tm_probe"
	allowance := OutputOverheadBytes(topic)
	if got := (TopicSize{Outputs: 3, Bytes: 100, Overhead: 2 * allowance}).Charged(); got != 100+2*allowance {
		t.Fatalf("Charged = %d", got)
	}
	if got := (TopicSize{Outputs: 3, Bytes: 100, Overhead: 2 * allowance}).LegacyOutputs(topic); got != 1 {
		t.Fatalf("LegacyOutputs = %d, want 1", got)
	}
	if got := (TopicSize{Outputs: ^uint64(0), Bytes: 1, Overhead: ^uint64(0)}).Charged(); got != ^uint64(0) {
		t.Fatalf("Charged did not saturate: %d", got)
	}
}

// Outputs stored before the allowance are never charged it: not when counted,
// not when the counter is rebuilt, and removing one takes nothing from the
// allowance of the outputs stored since. A counter written before the allowance
// (16 bytes) reads as every output being one of those.
func TestTopicSizeKeepsLegacyOutputsOutOfTheAllowance(t *testing.T) {
	const topic = "tm_legacy_probe"
	s, db := newStore(t)
	mustRebuild(t, s, topic)
	beef, tx := sizedBeef(t, 9, 3)
	if err := s.InsertOutputs(ctxBg(), topic, tx.TxID(), []uint32{0, 1, 2}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	allowance := OutputOverheadBytes(topic)
	if size := mustTopicSize(t, s, topic); size.Overhead != 3*allowance || size.LegacyOutputs(topic) != 0 {
		t.Fatalf("three new outputs: %+v", size)
	}
	// Output 0 becomes one stored before the allowance: its mark is dropped.
	op := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
	key := outputKey(topic, op)
	raw, err := db.Get(key, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := decodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	rec.Allowance = false
	body, err := encodeRecord(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put(key, body, nil); err != nil {
		t.Fatal(err)
	}
	rebuilt := mustRebuild(t, s, topic)
	if rebuilt.Overhead != 2*allowance || rebuilt.LegacyOutputs(topic) != 1 || rebuilt.Charged() != rebuilt.Bytes+2*allowance {
		t.Fatalf("rebuild with one legacy output: %+v", rebuilt)
	}
	// Removing the legacy output leaves the others' allowance; removing a new one takes its own.
	if err := s.DeleteOutput(ctxBg(), op, topic); err != nil {
		t.Fatal(err)
	}
	if got := mustTopicSize(t, s, topic); got.Overhead != 2*allowance || got.Outputs != 2 {
		t.Fatalf("after removing the legacy output: %+v", got)
	}
	if err := s.DeleteOutput(ctxBg(), &transaction.Outpoint{Txid: *tx.TxID(), Index: 1}, topic); err != nil {
		t.Fatal(err)
	}
	live := mustTopicSize(t, s, topic)
	if live.Overhead != allowance || live != mustRebuild(t, s, topic) {
		t.Fatalf("after removing a new output: live %+v, rebuilt %+v", live, mustRebuild(t, s, topic))
	}
	// A counter written before the allowance has no allowance key.
	if err := db.Delete(topicOverheadKey(topic), nil); err != nil {
		t.Fatal(err)
	}
	if got := mustTopicSize(t, s, topic); got.Overhead != 0 || got.Outputs != live.Outputs || got.Bytes != live.Bytes {
		t.Fatalf("a counter without the allowance field reads %+v, want %d outputs, %d bytes and no allowance", got, live.Outputs, live.Bytes)
	}
}

// v3.10.1 decodeTopicSize (git show v3.10.1:internal/overlay/storage/topic_size.go)
// reads only a 16-byte counter, and its DeleteOutput errors on any other
// length. A rollback restarts it on this data, so the counter must stay that
// form with the allowance beside it, and what the previous release does to it
// (it changes the counts, never the allowance key) is made right by the next
// rebuild.
func TestTopicCounterStaysReadableByThePreviousRelease(t *testing.T) {
	const topic = "tm_rollback_probe"
	s, db := newStore(t)
	mustRebuild(t, s, topic)
	beef, tx := sizedBeef(t, 9, 3)
	if err := s.InsertOutputs(ctxBg(), topic, tx.TxID(), []uint32{0, 1, 2}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := db.Get(topicSizeKey(topic), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 16 {
		t.Fatalf("the counter is %d bytes; the previous release refuses any but 16", len(raw))
	}
	allowance := OutputOverheadBytes(topic)
	live := mustTopicSize(t, s, topic)
	if live.Outputs != 3 || live.Overhead != 3*allowance {
		t.Fatalf("counter %+v, want 3 outputs and %d allowance", live, 3*allowance)
	}
	// The previous release removes an output: it rewrites the 16-byte counter and
	// leaves the allowance key and the records' allowance marks as they are.
	previous := TopicSize{Outputs: live.Outputs - 1, Bytes: live.Bytes - live.Bytes/3}
	if err := db.Put(topicSizeKey(topic), encodeTopicSize(previous), nil); err != nil {
		t.Fatal(err)
	}
	// Back on this release: the boot rebuild recounts both keys from the records.
	rebuilt := mustRebuild(t, s, topic)
	if got := mustTopicSize(t, s, topic); got != rebuilt {
		t.Fatalf("counter %+v after the rebuild, want %+v", got, rebuilt)
	}
	// The records still hold the three outputs, so the rebuild must bring back
	// exactly what the writes counted, not what the previous release left.
	if rebuilt != live {
		t.Fatalf("rebuilt counter %+v differs from the records' count %+v", rebuilt, live)
	}
	if rebuilt.Outputs == previous.Outputs {
		t.Fatalf("the rebuild kept the previous release's count %d", previous.Outputs)
	}
}
