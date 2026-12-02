package storage

import (
	"testing"
	"time"

	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestFindMemberUTXOsResumesStrictlyAfterOutpoint(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := New(db)
	store.SetClock(func() time.Time { return time.Unix(10, 0) })
	const topic = "tm_member_cursor"
	for i := uint32(1); i <= 2_500; i++ {
		tx, _ := backfillTestBEEF(t, i)
		if err := store.InsertOutputs(t.Context(), topic, tx.TxID(), []uint32{0}, nil, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	first, err := store.FindMemberUTXOsForTopic(t.Context(), topic, 0, nil, 1_000, false)
	if err != nil || len(first) != 1_000 {
		t.Fatalf("first page = %d, %v", len(first), err)
	}
	after := first[len(first)-1].Outpoint
	second, err := store.FindMemberUTXOsForTopic(t.Context(), topic, first[len(first)-1].Score, &after, 1_000, false)
	if err != nil || len(second) != 1_000 {
		t.Fatalf("second page = %d, %v", len(second), err)
	}
	if second[0].Outpoint == after {
		t.Fatal("exclusive member cursor repeated its after outpoint")
	}
	after = second[len(second)-1].Outpoint
	third, err := store.FindMemberUTXOsForTopic(t.Context(), topic, second[len(second)-1].Score, &after, 1_000, false)
	if err != nil || len(third) != 500 {
		t.Fatalf("third page = %d, %v", len(third), err)
	}
}

func TestMemberSyncCursorPersistsScoreAndOutpointAndSeedsFromLegacyScore(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	store := New(db)
	const peer, topic = "https://peer.invalid", "tm_member_cursor"
	if err := store.UpdateLastInteraction(t.Context(), peer, topic, 7); err != nil {
		t.Fatal(err)
	}
	score, after, err := store.GetMemberSyncCursor(t.Context(), peer, topic)
	if err != nil || score != 7 || after != nil {
		t.Fatalf("legacy-seeded cursor = %v/%v, %v", score, after, err)
	}
	tx := transaction.NewTransaction()
	cursorAfter := &transaction.Outpoint{Txid: *tx.TxID(), Index: 3}
	if err := store.UpdateMemberSyncCursor(t.Context(), peer, topic, 9, cursorAfter); err != nil {
		t.Fatal(err)
	}
	score, after, err = store.GetMemberSyncCursor(t.Context(), peer, topic)
	if err != nil || score != 9 || after == nil || !after.Equal(cursorAfter) {
		t.Fatalf("stored cursor = %v/%v, %v", score, after, err)
	}
	if legacy, err := store.GetLastInteraction(t.Context(), peer, topic); err != nil || legacy != 9 {
		t.Fatalf("legacy score mirror = %v, %v", legacy, err)
	}
}
