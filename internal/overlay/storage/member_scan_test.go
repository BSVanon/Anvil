package storage

import (
	"context"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func memberScanFixture(t *testing.T, topic string, spent, live int) (*Storage, []*transaction.Outpoint) {
	t.Helper()
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := New(db)
	store.SetClock(func() time.Time { return time.Unix(10, 0) })
	var all []*transaction.Outpoint
	for i := 1; i <= spent+live; i++ {
		tx, _ := backfillTestBEEF(t, uint32(i))
		if err := store.InsertOutputs(t.Context(), topic, tx.TxID(), []uint32{0}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
		all = append(all, &transaction.Outpoint{Txid: *tx.TxID(), Index: 0})
	}
	return store, all
}

// A long run of spent entries ends the page at the scan bound with a resume
// position, and walking from the resume position reaches the live entries.
func TestMemberScanBoundEndsAPageWithAResumeThatAdvances(t *testing.T) {
	const topic = "tm_member_scan"
	old := MemberScanBound
	MemberScanBound = 50
	t.Cleanup(func() { MemberScanBound = old })
	store, all := memberScanFixture(t, topic, 120, 3)
	spendTx, _ := backfillTestBEEF(t, 9_999)
	if err := store.MarkUTXOsAsSpent(t.Context(), all[:120], topic, spendTx.TxID()); err != nil {
		t.Fatal(err)
	}
	restoreStaleIndex(t, store, topic, all[:120])
	var after *transaction.Outpoint
	var since float64
	var live int
	pages := 0
	for {
		out, resume, err := store.ScanMemberUTXOsForTopic(t.Context(), topic, since, after, 10, false)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		live += len(out)
		if resume == nil {
			break
		}
		if after != nil && resume.After == *after {
			t.Fatal("resume did not advance")
		}
		since, after = resume.Score, &resume.After
		if pages > 10 {
			t.Fatal("scan never finished")
		}
	}
	if live != 3 {
		t.Fatalf("live entries reached = %d, want 3", live)
	}
	if pages < 3 {
		t.Fatalf("pages = %d, the bound did not split the spent run", pages)
	}
}

func TestMemberScanStopsOnCancelledContextInsideTheLoop(t *testing.T) {
	const topic = "tm_member_scan_ctx"
	store, all := memberScanFixture(t, topic, 200, 0)
	spendTx, _ := backfillTestBEEF(t, 9_999)
	if err := store.MarkUTXOsAsSpent(t.Context(), all, topic, spendTx.TxID()); err != nil {
		t.Fatal(err)
	}
	restoreStaleIndex(t, store, topic, all)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := store.ScanMemberUTXOsForTopic(ctx, topic, 0, nil, 10, false); err == nil {
		t.Fatal("cancelled context accepted")
	}
}

// A context cancelled after the call starts is noticed inside the loop: the
// ctx here reports cancelled only from its second Err call on.
type lateCancelCtx struct {
	context.Context
	calls int
}

func (c *lateCancelCtx) Err() error {
	c.calls++
	if c.calls > 1 {
		return context.Canceled
	}
	return nil
}

func TestMemberScanChecksContextInsideTheLoop(t *testing.T) {
	const topic = "tm_member_scan_loop"
	store, all := memberScanFixture(t, topic, 200, 0)
	spendTx, _ := backfillTestBEEF(t, 9_999)
	if err := store.MarkUTXOsAsSpent(t.Context(), all, topic, spendTx.TxID()); err != nil {
		t.Fatal(err)
	}
	restoreStaleIndex(t, store, topic, all)
	ctx := &lateCancelCtx{Context: t.Context()}
	if _, _, err := store.ScanMemberUTXOsForTopic(ctx, topic, 0, nil, 10, false); err == nil {
		t.Fatal("cancellation inside the loop was not noticed")
	}
}

// restoreStaleIndex puts the score index entries back for spent records, the
// leftover a long spent run in the index stands for.
func restoreStaleIndex(t *testing.T, store *Storage, topic string, ops []*transaction.Outpoint) {
	t.Helper()
	for _, op := range ops {
		rec, err := store.loadRecord(op, &topic)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.db.Put(topicIndexKey(topic, rec.Score, op), nil, nil); err != nil {
			t.Fatal(err)
		}
	}
}
