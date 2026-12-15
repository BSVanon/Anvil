package v3engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"

	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
)

func multiOutputBeef(t *testing.T, lock uint32, outputs int) (*transaction.Beef, *transaction.Transaction) {
	t.Helper()
	tx := transaction.NewTransaction()
	tx.LockTime = lock
	locking := script.Script{script.OpTRUE}
	for i := 0; i < outputs; i++ {
		tx.AddOutput(&transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking})
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	return beef, tx
}

// stripStoredCharges removes the stored charge from every record of topic, the
// shape of a record written before the counter existed.
func stripStoredCharges(t *testing.T, db *leveldb.DB, topic string) int {
	t.Helper()
	iter := db.NewIterator(util.BytesPrefix([]byte("ovl3:"+topic+":")), nil)
	defer iter.Release()
	count := 0
	for iter.Next() {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(iter.Value(), &fields); err != nil {
			t.Fatal(err)
		}
		if _, ok := fields["bytes"]; !ok {
			t.Fatal("a new record carries no stored charge")
		}
		delete(fields, "bytes")
		body, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Put(append([]byte(nil), iter.Key()...), body, nil); err != nil {
			t.Fatal(err)
		}
		count++
	}
	return count
}

// TestBootCountsLegacyDeclaredTopicRecords fails if boot stops rebuilding the
// stored-size counter: without it no counter exists after addConfiguredTopics.
func TestBootCountsLegacyDeclaredTopicRecords(t *testing.T) {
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
	ctx := context.Background()
	beef, tx := multiOutputBeef(t, 1, 6)
	if err := store.InsertOutputs(ctx, "tm_alpha", tx.TxID(), []uint32{0, 1, 2, 3, 4, 5}, nil, beef, nil); err != nil {
		t.Fatal(err)
	}
	if got := stripStoredCharges(t, db, "tm_alpha"); got != 6 {
		t.Fatalf("stripped %d records", got)
	}
	if _, ok, _ := store.TopicStoredSize("tm_alpha"); ok {
		t.Fatal("a counter exists before boot")
	}

	cfg := &Config{Storage: store, LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{}, TopicMaxBytes: 1 << 30}
	if err := addConfiguredTopics(cfg, nilLogger(), make(map[string]engine.TopicManager), make(map[string]engine.LookupService)); err != nil {
		t.Fatal(err)
	}
	size, ok, err := store.TopicStoredSize("tm_alpha")
	if err != nil || !ok || size.Outputs != 6 || size.Bytes == 0 {
		t.Fatalf("after boot size=%+v ok=%v err=%v", size, ok, err)
	}
	// Writes after boot keep the count the next boot would rebuild.
	more, moreTx := multiOutputBeef(t, 2, 3)
	if err := store.InsertOutputs(ctx, "tm_alpha", moreTx.TxID(), []uint32{0, 1, 2}, nil, more, nil); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteOutput(ctx, &transaction.Outpoint{Txid: *tx.TxID(), Index: 4}, "tm_alpha"); err != nil {
		t.Fatal(err)
	}
	kept, _, _ := store.TopicStoredSize("tm_alpha")
	rebuilt, err := store.RebuildTopicSize(ctx, "tm_alpha")
	if err != nil || kept != rebuilt || kept.Outputs != 8 {
		t.Fatalf("kept=%+v rebuilt=%+v err=%v", kept, rebuilt, err)
	}
}

// submitQuotaTxs returns a large transaction with one declared output and a
// small one. The large one's BEEF dwarfs the declared index record it creates,
// so a quota set to its stored size leaves the index check clear and trips only
// the stored-bytes check.
func submitQuotaTxs(t *testing.T) (large, small *transaction.Transaction) {
	t.Helper()
	data := script.Script(append([]byte{0x00, 0x6a, 0x4d, 0xb8, 0x0b}, make([]byte, 3000)...))
	large = overlaytest.SpendingTx(t, append(offerOutputs(t, 1_000), &transaction.TransactionOutput{LockingScript: &data})...)
	small = overlaytest.SpendingTx(t, offerOutputs(t, 500)...)
	return large, small
}

func submitQuotaTx(t *testing.T, eng *engine.Engine, tx *transaction.Transaction) error {
	t.Helper()
	_, err := Submit(context.Background(), eng, overlay.TaggedBEEF{
		Beef: encodeFixtureBEEF(t, tx, true), Topics: []string{commitDeclaredTopic},
	}, engine.SubmitModeCurrent, nil)
	return err
}

// TestSubmitPastStoredBytesQuotaIsRefusedAndStoresNothing drives the refusal
// through engine Submit: the first submit is admitted, the second is refused by
// the stored-bytes check, and the refusal leaves the store as it was.
func TestSubmitPastStoredBytesQuotaIsRefusedAndStoresNothing(t *testing.T) {
	large, small := submitQuotaTxs(t)
	probe := newStallingEngineQuota(t, nil, 0)
	if err := submitQuotaTx(t, probe.eng, large); err != nil {
		t.Fatal(err)
	}
	size, ok, err := probe.store.TopicStoredSize(commitDeclaredTopic)
	if err != nil || !ok || size.Outputs != 1 || size.Bytes < 3000 {
		t.Fatalf("probe size=%+v ok=%v err=%v", size, ok, err)
	}

	se := newStallingEngineQuota(t, nil, int64(size.Bytes))
	if err := submitQuotaTx(t, se.eng, large); err != nil {
		t.Fatalf("submit under the quota: %v", err)
	}
	before, _, _ := se.store.TopicStoredSize(commitDeclaredTopic)
	if before != size {
		t.Fatalf("size after the first submit=%+v, want %+v", before, size)
	}
	if err := submitQuotaTx(t, se.eng, small); !errors.Is(err, ErrDeclaredStorageFull) {
		t.Fatalf("submit past the quota: %v", err)
	}
	ctx := context.Background()
	topic := commitDeclaredTopic
	stored := &transaction.Outpoint{Txid: *large.TxID(), Index: 0}
	if out, err := se.store.FindOutput(ctx, stored, &topic, nil, false); err != nil || out == nil || out.Spent {
		t.Fatalf("the stored output changed: %+v, %v", out, err)
	}
	refused := &transaction.Outpoint{Txid: *small.TxID(), Index: 0}
	if out, err := se.store.FindOutput(ctx, refused, &topic, nil, false); !errors.Is(err, engine.ErrNotFound) {
		t.Fatalf("the refused submit stored an output: %+v, %v", out, err)
	}
	if applied, err := se.store.DoesAppliedTransactionExist(ctx, &overlay.AppliedTransaction{Txid: small.TxID(), Topic: topic}); err != nil || applied {
		t.Fatalf("the refused submit is recorded as applied: %v, %v", applied, err)
	}
	if after, _, _ := se.store.TopicStoredSize(topic); after != before {
		t.Fatalf("size changed across the refusal: %+v -> %+v", before, after)
	}
}

func TestGASPStoredBytesRefusalIsCounted(t *testing.T) {
	large, small := submitQuotaTxs(t)
	probe := newStallingEngineQuota(t, nil, 0)
	if err := submitQuotaTx(t, probe.eng, large); err != nil {
		t.Fatal(err)
	}
	size, counted, err := probe.store.TopicStoredSize(commitDeclaredTopic)
	if err != nil || !counted || size.Bytes == 0 {
		t.Fatalf("probe size=%+v counted=%t err=%v", size, counted, err)
	}
	se := newStallingEngineQuota(t, nil, int64(size.Bytes))
	if err := submitQuotaTx(t, se.eng, large); err != nil {
		t.Fatal(err)
	}
	smallBEEF := encodeFixtureBEEF(t, small, true)
	parsed, _, txid, err := transaction.ParseBeef(smallBEEF)
	if err != nil {
		t.Fatal(err)
	}
	manager, ok := se.eng.GetTopicManager(commitDeclaredTopic)
	if !ok {
		t.Fatal("declared manager is not registered")
	}
	for name, ctx := range map[string]context.Context{
		"anchor dry run": withDryRun(t.Context()),
		"needed inputs":  t.Context(),
	} {
		if _, err := manager.IdentifyAdmissibleOutputs(ctx, parsed, txid, nil); !errors.Is(err, ErrDeclaredStorageFull) {
			t.Fatalf("%s admission error=%v", name, err)
		}
	}
	if got := se.declaredService.StoredBytesRefusals(); got != 0 {
		t.Fatalf("dry-run admission checks counted %d stored-bytes refusals", got)
	}
	storage := submitFinallyGASPStorage{
		inner: submittingGASPStorage{eng: se.eng, tagged: overlay.TaggedBEEF{
			Beef: smallBEEF, Topics: []string{commitDeclaredTopic},
		}},
		eng: se.eng, topic: commitDeclaredTopic, proofs: newGraphProofHeights(), graphs: newGraphRecords(),
	}
	if err := storage.FinalizeGraph(t.Context(), nil); !errors.Is(err, ErrDeclaredStorageFull) {
		t.Fatalf("GASP finalization error=%v", err)
	}
	if got := se.declaredService.StoredBytesRefusals(); got != 1 {
		t.Fatalf("GASP stored-bytes refusals=%d, want 1", got)
	}
	live, _, err := se.store.TopicStoredSize(commitDeclaredTopic)
	if err != nil {
		t.Fatal(err)
	}
	rebuilt, err := se.store.RebuildTopicSize(t.Context(), commitDeclaredTopic)
	if err != nil || rebuilt != live {
		t.Fatalf("live size %+v, rebuilt %+v, err %v", live, rebuilt, err)
	}
}
