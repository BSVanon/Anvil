package v3engine

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func quotaTestBeef(t *testing.T, lock uint32) (*transaction.Beef, *transaction.Transaction) {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.LockTime = lock
	locking := script.Script{script.OpTRUE}
	tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	return beef, tx
}

func TestDeclaredTopicRefusesAdmissionOverStoredBytesQuota(t *testing.T) {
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
	storedBeef, storedTx := quotaTestBeef(t, 1)
	if err := store.InsertOutputs(context.Background(), "tm_alpha", storedTx.TxID(), []uint32{0}, nil, storedBeef, nil); err != nil {
		t.Fatal(err)
	}
	size, err := store.RebuildTopicSize(context.Background(), "tm_alpha")
	if err != nil || size.Outputs != 1 || size.Bytes == 0 {
		t.Fatalf("size=%+v err=%v", size, err)
	}
	newBeef, newTx := quotaTestBeef(t, 2)
	admit := func(quota int64) (overlayCount int, err error) {
		managers := make(map[string]engine.TopicManager)
		cfg := &Config{Storage: store, LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{}, TopicMaxBytes: quota}
		if err := addConfiguredTopics(cfg, nilLogger(), managers, make(map[string]engine.LookupService)); err != nil {
			t.Fatal(err)
		}
		instructions, err := managers["tm_alpha"].IdentifyAdmissibleOutputs(context.Background(), newBeef, newTx.TxID(), nil)
		return len(instructions.OutputsToAdmit), err
	}
	if count, err := admit(int64(size.Charged()) + 1); err != nil || count != 1 {
		t.Fatalf("under quota: admitted=%d err=%v", count, err)
	}
	if count, err := admit(int64(size.Charged())); !errors.Is(err, ErrDeclaredStorageFull) || count != 0 {
		t.Fatalf("at quota: admitted=%d err=%v", count, err)
	}
	// The refusal stored nothing and deleted nothing.
	after, _, err := store.TopicStoredSize("tm_alpha")
	if err != nil || after != size {
		t.Fatalf("size after refusal=%+v err=%v", after, err)
	}
	quotas := DeclaredTopicQuotas(store, []string{"tm_alpha", "tm_other"}, int64(size.Charged()))
	if len(quotas) != 2 || !quotas[0].Counted || !quotas[0].OverQuota() || quotas[0].Outputs != 1 || quotas[1].Counted || quotas[1].OverQuota() {
		t.Fatalf("quotas=%+v", quotas)
	}
	if DeclaredTopicQuotas(store, []string{"tm_alpha"}, int64(size.Charged())+1)[0].OverQuota() {
		t.Fatal("a topic under its quota reads as over")
	}
}

func TestDeclaredTopicQuotaWarningRearmsAfterUsageDrops(t *testing.T) {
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
	storedBeef, storedTx := quotaTestBeef(t, 1)
	if err := store.InsertOutputs(context.Background(), "tm_alpha", storedTx.TxID(), []uint32{0}, nil, storedBeef, nil); err != nil {
		t.Fatal(err)
	}
	size, err := store.RebuildTopicSize(context.Background(), "tm_alpha")
	if err != nil || size.Bytes == 0 {
		t.Fatalf("rebuild size=%+v err=%v", size, err)
	}
	quota := int64(size.Charged()) * 100 / 79
	if got := DeclaredTopicQuotas(store, []string{"tm_alpha"}, quota)[0].UsedPercent(); got != 79 {
		t.Fatalf("initial usage = %d%%, want 79%%", got)
	}
	var logs bytes.Buffer
	managers := make(map[string]engine.TopicManager)
	cfg := &Config{
		Storage: store, LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{},
		TopicMaxBytes: quota, TopicQuotaWarnPercent: 80,
	}
	if err := addConfiguredTopics(cfg, slog.New(slog.NewTextHandler(&logs, nil)), managers, make(map[string]engine.LookupService)); err != nil {
		t.Fatal(err)
	}
	admitAndStore := func(lock uint32) (*transaction.Transaction, error) {
		beef, tx := quotaTestBeef(t, lock)
		instructions, err := managers["tm_alpha"].IdentifyAdmissibleOutputs(context.Background(), beef, tx.TxID(), nil)
		if err != nil {
			return tx, err
		}
		if len(instructions.OutputsToAdmit) != 1 {
			t.Fatalf("admitted outputs=%d, want 1", len(instructions.OutputsToAdmit))
		}
		return tx, store.InsertOutputs(context.Background(), "tm_alpha", tx.TxID(), instructions.OutputsToAdmit, nil, beef, nil)
	}
	crossingTx, err := admitAndStore(2)
	if err != nil {
		t.Fatalf("crossing admission = %v", err)
	}
	if got := strings.Count(logs.String(), "declared topic storage near quota"); got != 1 {
		t.Fatalf("warnings on crossing admission = %d, logs=%q", got, logs.String())
	}
	if _, err := admitAndStore(3); !errors.Is(err, ErrDeclaredStorageFull) {
		t.Fatalf("second admission at quota = %v", err)
	}
	if got := strings.Count(logs.String(), "declared topic storage near quota"); got != 1 {
		t.Fatalf("warnings after second admission = %d, logs=%q", got, logs.String())
	}
	if err := store.DeleteOutput(context.Background(), &transaction.Outpoint{Txid: *crossingTx.TxID(), Index: 0}, "tm_alpha"); err != nil {
		t.Fatal(err)
	}
	if _, err := admitAndStore(4); err != nil {
		t.Fatalf("re-crossing admission = %v", err)
	}
	if got := strings.Count(logs.String(), "declared topic storage near quota"); got != 2 {
		t.Fatalf("warnings after re-crossing = %d, logs=%q", got, logs.String())
	}
	if got := DeclaredTopicQuotas(store, []string{"tm_alpha"}, quota)[0].UsedPercent(); got < 80 {
		t.Fatalf("re-crossed usage = %d%%, want at least 80%%", got)
	}
}
