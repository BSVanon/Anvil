package storage

import (
	"bytes"
	"errors"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func backfillTestBEEF(t testing.TB, lockTime uint32) (*transaction.Transaction, []byte) {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.LockTime = lockTime
	lock := script.Script{script.OpTRUE}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &lock})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	body, err := storableBeefBytes(beef)
	if err != nil {
		t.Fatal(err)
	}
	return tx, body
}

func seedBackfillBEEF(t testing.TB, db *leveldb.DB, lockTime uint32) *transaction.Transaction {
	t.Helper()
	tx, body := backfillTestBEEF(t, lockTime)
	if err := db.Put(beefKey(tx.TxID()), body, nil); err != nil {
		t.Fatal(err)
	}
	return tx
}

func TestBackfillGASPNodeSizesFillsMissingRecordsOnce(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	first := seedBackfillBEEF(t, db, 1)
	second := seedBackfillBEEF(t, db, 2)
	existing := bytes.Repeat([]byte{0x5a}, gaspNodeSizeRecordBytes)
	if err := db.Put(gaspNodeSizeKey(second.TxID()), existing, nil); err != nil {
		t.Fatal(err)
	}

	store := New(db)
	if _, err := store.BackfillGASPNodeSizes(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if raw, proof, err := store.GASPNodeSize(t.Context(), first.TxID()); err != nil || raw != int64(first.Size()) || proof != 0 {
		t.Fatalf("backfilled size = %d/%d, %v; want %d/0", raw, proof, err, first.Size())
	}
	gotExisting, err := db.Get(gaspNodeSizeKey(second.TxID()), nil)
	if err != nil || !bytes.Equal(gotExisting, existing) {
		t.Fatalf("existing size record changed: %x, %v", gotExisting, err)
	}
	if _, err := db.Get(gaspNodeSizeBackfillDoneKey, nil); err != nil {
		t.Fatalf("done marker: %v", err)
	}
	if err := db.Delete(gaspNodeSizeKey(first.TxID()), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BackfillGASPNodeSizes(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(gaspNodeSizeKey(first.TxID()), nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("marked backfill ran twice: %v", err)
	}
}

func TestBackfillGASPNodeSizesSkipsDamagedBEEFAndCompletes(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	valid := seedBackfillBEEF(t, db, 3)
	damaged, body := backfillTestBEEF(t, 4)
	if err := db.Put(beefKey(damaged.TxID()), overlaytest.DamagedStoredBEEF(t, body), nil); err != nil {
		t.Fatal(err)
	}

	skipped, err := New(db).BackfillGASPNodeSizes(t.Context(), nil)
	if err != nil || skipped != 1 {
		t.Fatalf("backfill skipped=%d err=%v, want 1, nil", skipped, err)
	}
	if _, err := db.Get(gaspNodeSizeBackfillDoneKey, nil); err != nil {
		t.Fatalf("done marker: %v", err)
	}
	if _, _, err := New(db).GASPNodeSize(t.Context(), valid.TxID()); err != nil {
		t.Fatalf("valid size: %v", err)
	}
	if _, _, err := New(db).GASPNodeSize(t.Context(), damaged.TxID()); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("damaged size record: %v", err)
	}
}

func TestInterruptedGASPNodeSizeBackfillRepeatsToIdenticalState(t *testing.T) {
	open := func(t *testing.T) *leveldb.DB {
		t.Helper()
		db, err := leveldb.OpenFile(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	interrupted, clean := open(t), open(t)
	for i := uint32(1); i <= 3; i++ {
		seedBackfillBEEF(t, interrupted, i)
		seedBackfillBEEF(t, clean, i)
	}
	store := New(interrupted)
	store.nodeSizeBackfillRecordsPerBatch = 1
	store.nodeSizeBackfillBatchHook = func(processed int) error {
		if processed == 1 {
			return errors.New("simulated interruption")
		}
		return nil
	}
	if _, err := store.BackfillGASPNodeSizes(t.Context(), nil); err == nil {
		t.Fatal("interrupted backfill succeeded")
	}
	if _, err := interrupted.Get(gaspNodeSizeBackfillDoneKey, nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("interrupted backfill wrote marker: %v", err)
	}
	resumed := New(interrupted)
	if _, err := resumed.BackfillGASPNodeSizes(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := New(clean).BackfillGASPNodeSizes(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	for i := uint32(1); i <= 3; i++ {
		tx, _ := backfillTestBEEF(t, i)
		got, err := interrupted.Get(gaspNodeSizeKey(tx.TxID()), nil)
		if err != nil {
			t.Fatal(err)
		}
		want, err := clean.Get(gaspNodeSizeKey(tx.TxID()), nil)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("record %d differs after resume: %x/%x, %v", i, got, want, err)
		}
	}
}

func TestBackfillGASPNodeSizesReportsEachTenThousandRecords(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for i := uint32(1); i <= 10_000; i++ {
		seedBackfillBEEF(t, db, i)
	}
	var reports []int
	if _, err := New(db).BackfillGASPNodeSizes(t.Context(), func(processed int) { reports = append(reports, processed) }); err != nil {
		t.Fatal(err)
	}
	if len(reports) != 1 || reports[0] != 10_000 {
		t.Fatalf("progress reports = %v, want [10000]", reports)
	}
}

func BenchmarkBackfillGASPNodeSizes10000(b *testing.B) {
	for n := 0; n < b.N; n++ {
		db, err := leveldb.OpenFile(b.TempDir(), nil)
		if err != nil {
			b.Fatal(err)
		}
		for i := uint32(1); i <= 10_000; i++ {
			seedBackfillBEEF(b, db, i)
		}
		b.StartTimer()
		if _, err := New(db).BackfillGASPNodeSizes(b.Context(), nil); err != nil {
			b.Fatal(err)
		}
		b.StopTimer()
		_ = db.Close()
	}
}
