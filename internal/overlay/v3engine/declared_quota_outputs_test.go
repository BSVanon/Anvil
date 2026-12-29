package v3engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

// A transaction with many small outputs costs one BEEF in the topic's size
// counter but a record and several index entries for every output. The quota
// counts that per-output disk too, so such a topic is refused at the quota even
// while its BEEF bytes alone are far below it.
func TestDeclaredTopicQuotaCountsPerOutputRecordsAndIndexes(t *testing.T) {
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
	// What the outputs' records and indexes measurably hold on disk, per output
	// (storage's own test pins its allowance above this).
	const measuredDiskPerOutput = 500
	locking := script.Script{script.OpTRUE}
	tx := transaction.NewTransaction()
	vouts := make([]uint32, outputs)
	for i := range vouts {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
		vouts[i] = uint32(i)
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.InsertOutputs(context.Background(), "tm_alpha", tx.TxID(), vouts, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	size, err := store.RebuildTopicSize(context.Background(), "tm_alpha")
	if err != nil || size.Outputs != outputs {
		t.Fatalf("size=%+v err=%v", size, err)
	}
	// The BEEF is a few hundred bytes; the outputs' records and indexes are
	// tens of kilobytes. Leave room for the rebuilt lookup index to isolate
	// refusal by the separate stored-output quota.
	quota := int64(size.Bytes) * 20
	if uint64(quota) >= size.Outputs*measuredDiskPerOutput {
		t.Fatalf("test setup: quota %d is not below the outputs' allowance", quota)
	}

	nextBeef, nextTx := quotaTestBeef(t, 7)
	managers := make(map[string]engine.TopicManager)
	cfg := &Config{Storage: store, LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{}, TopicMaxBytes: quota}
	if err := addConfiguredTopics(cfg, nilLogger(), managers, make(map[string]engine.LookupService)); err != nil {
		t.Fatal(err)
	}
	instructions, err := managers["tm_alpha"].IdentifyAdmissibleOutputs(context.Background(), nextBeef, nextTx.TxID(), nil)
	if !errors.Is(err, ErrDeclaredStorageFull) || len(instructions.OutputsToAdmit) != 0 {
		t.Fatalf("a topic whose outputs hold %d bytes of records and indexes was admitted under a %d-byte quota: admitted=%d err=%v",
			size.Outputs*measuredDiskPerOutput, quota, len(instructions.OutputsToAdmit), err)
	}
	report := DeclaredTopicQuotas(store, []string{"tm_alpha"}, quota)[0]
	if !report.OverQuota() || report.UsedPercent() < 100 {
		t.Fatalf("operator report does not show the topic over its quota: %+v used=%d%%", report, report.UsedPercent())
	}
}
