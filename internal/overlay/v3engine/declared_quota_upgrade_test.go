package v3engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func manyOutputBeef(t *testing.T, lock uint32, outputs int) (*transaction.Beef, *transaction.Transaction, []uint32) {
	t.Helper()
	locking := script.Script{script.OpTRUE}
	tx := transaction.NewTransaction()
	tx.LockTime = lock
	vouts := make([]uint32, outputs)
	for i := range vouts {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
		vouts[i] = uint32(i)
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	return beef, tx, vouts
}

// storedBeforeTheAllowance rewrites a topic's stored state into what a node
// running the release before the per-output allowance left on disk: records
// without the allowance mark, and the counter without its third field.
func storedBeforeTheAllowance(t *testing.T, db *leveldb.DB, topic string) {
	t.Helper()
	iter := db.NewIterator(util.BytesPrefix([]byte("ovl3:"+topic+":")), nil)
	defer iter.Release()
	for iter.Next() {
		var record map[string]json.RawMessage
		if err := json.Unmarshal(iter.Value(), &record); err != nil {
			t.Fatal(err)
		}
		if _, marked := record["ovh"]; !marked {
			t.Fatal("test setup: a record written by this version carries no allowance mark")
		}
		delete(record, "ovh")
		body, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Put(append([]byte(nil), iter.Key()...), body, nil); err != nil {
			t.Fatal(err)
		}
	}
	counter, err := db.Get([]byte("tsz3:"+topic), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte("tsz3:"+topic), counter[:16], nil); err != nil {
		t.Fatal(err)
	}
}

// A node upgraded from a release whose quota counted BEEF alone must not refuse
// a topic that was admitting: the outputs it stored before count as they did,
// even when the BEEF and the new allowance together would reach the quota. Outputs
// stored after the upgrade are charged the allowance.
func TestDeclaredTopicStillAdmitsAfterTheUpgrade(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "tm_alpha.json"), declarationBytes("tm_alpha", "ls_alpha"), 0o640); err != nil {
		t.Fatal(err)
	}
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := anvilstorage.New(db)

	const outputs = 40
	beef, tx, vouts := manyOutputBeef(t, 1, outputs)
	if err := store.InsertOutputs(context.Background(), "tm_alpha", tx.TxID(), vouts, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	size, err := store.RebuildTopicSize(context.Background(), "tm_alpha")
	if err != nil || size.Outputs != outputs {
		t.Fatalf("size=%+v err=%v", size, err)
	}
	storedBeforeTheAllowance(t, db, "tm_alpha")

	// Keep both the BEEF and rebuilt lookup index under the quota, while going
	// over it if every stored output receives the new storage allowance.
	quota := int64(size.Bytes + outputs*anvilstorage.OutputOverheadBytes("tm_alpha")/2)
	if int64(size.Bytes+outputs*anvilstorage.OutputOverheadBytes("tm_alpha")) < quota {
		t.Fatalf("test setup: bytes %d plus the allowance for %d outputs is under the quota %d", size.Bytes, outputs, quota)
	}

	managers := make(map[string]engine.TopicManager)
	cfg := &Config{Storage: store, LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{}, TopicMaxBytes: quota}
	if err := addConfiguredTopics(cfg, nilLogger(), managers, make(map[string]engine.LookupService)); err != nil {
		t.Fatal(err)
	}
	nextBeef, nextTx := quotaTestBeef(t, 7)
	instructions, err := managers["tm_alpha"].IdentifyAdmissibleOutputs(context.Background(), nextBeef, nextTx.TxID(), nil)
	if err != nil || len(instructions.OutputsToAdmit) == 0 {
		t.Fatalf("a topic that admitted before the upgrade refused after it: admitted=%d err=%v", len(instructions.OutputsToAdmit), err)
	}
	report := DeclaredTopicQuotas(store, []string{"tm_alpha"}, quota)[0]
	if report.OverQuota() || report.ChargedBytes != report.Bytes || report.LegacyOutputs != outputs {
		t.Fatalf("operator report after the upgrade: %+v (want charged = bytes, %d legacy outputs, not over quota)", report, outputs)
	}

	// Outputs stored after the upgrade are charged the allowance, and the same
	// admission now refuses.
	newBeef, newTx, newVouts := manyOutputBeef(t, 2, outputs)
	if err := store.InsertOutputs(context.Background(), "tm_alpha", newTx.TxID(), newVouts, nil, newBeef, nil); err != nil {
		t.Fatal(err)
	}
	instructions, err = managers["tm_alpha"].IdentifyAdmissibleOutputs(context.Background(), nextBeef, nextTx.TxID(), nil)
	if !errors.Is(err, ErrDeclaredStorageFull) || len(instructions.OutputsToAdmit) != 0 {
		t.Fatalf("outputs stored after the upgrade were not charged: admitted=%d err=%v", len(instructions.OutputsToAdmit), err)
	}
	report = DeclaredTopicQuotas(store, []string{"tm_alpha"}, quota)[0]
	if report.LegacyOutputs != outputs || report.Outputs != 2*outputs {
		t.Fatalf("report after new outputs: %+v (want %d legacy of %d)", report, outputs, 2*outputs)
	}
}

// A node with nothing stored before the allowance charges every output.
func TestDeclaredTopicOnAFreshNodeChargesEveryOutput(t *testing.T) {
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := anvilstorage.New(db)
	if _, err := store.RebuildTopicSize(context.Background(), "tm_alpha"); err != nil {
		t.Fatal(err)
	}
	const outputs = 10
	beef, tx, vouts := manyOutputBeef(t, 3, outputs)
	if err := store.InsertOutputs(context.Background(), "tm_alpha", tx.TxID(), vouts, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	size, ok, err := store.TopicStoredSize("tm_alpha")
	if err != nil || !ok {
		t.Fatalf("size=%+v ok=%v err=%v", size, ok, err)
	}
	if want := size.Bytes + outputs*anvilstorage.OutputOverheadBytes("tm_alpha"); size.Charged() != want || size.LegacyOutputs("tm_alpha") != 0 {
		t.Fatalf("a fresh topic charged %d (legacy %d), want %d with no legacy outputs", size.Charged(), size.LegacyOutputs("tm_alpha"), want)
	}
	rebuilt, err := store.RebuildTopicSize(context.Background(), "tm_alpha")
	if err != nil || rebuilt != size {
		t.Fatalf("a rebuild gives %+v (err %v), the live counter %+v", rebuilt, err, size)
	}
}
