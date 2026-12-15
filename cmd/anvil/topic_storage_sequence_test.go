package main

import (
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/BSVanon/Anvil/internal/overlay/v3engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func newTopicStorageSequenceEngine(t *testing.T) (*engine.Engine, *anvilstorage.Storage) {
	t.Helper()
	root := t.TempDir()
	open := func(name string) *leveldb.DB {
		db, err := leveldb.OpenFile(filepath.Join(root, name), nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	storageDB, lookupDB := open("storage"), open("lookup")
	topicsDir := filepath.Join(root, "topics")
	if err := os.MkdirAll(topicsDir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(topicsDir, "tm_neutral.json"), []byte(acceptanceDeclaration("51")), 0o640); err != nil {
		t.Fatal(err)
	}
	headersStore, err := headers.NewTestStore(filepath.Join(root, "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = headersStore.Close() })
	overlaytest.SeedFundingBlock(t, headersStore)
	store := anvilstorage.New(storageDB)
	eng, err := v3engine.New(&v3engine.Config{
		Storage: store, HeadersStore: headersStore, LookupDB: lookupDB,
		HostingURL: "https://anvil.test", DeclaredDir: topicsDir, TopicMaxBytes: 1000,
	})
	if err != nil {
		t.Fatal(err)
	}
	return eng, store
}

func topicStorageSequenceBEEF(t *testing.T, marker byte, outputs int) (overlay.TaggedBEEF, *transaction.Transaction, *transaction.Beef) {
	t.Helper()
	locking := script.Script{script.OpTRUE}
	txOutputs := make([]*transaction.TransactionOutput, outputs+1)
	for i := 0; i < outputs; i++ {
		txOutputs[i] = &transaction.TransactionOutput{Satoshis: 1, LockingScript: &locking}
	}
	data := script.Script(append([]byte{script.OpFALSE, script.OpRETURN, script.OpPUSHDATA2, 0xb8, 0x0b}, make([]byte, 3000)...))
	data[len(data)-1] = marker
	txOutputs[outputs] = &transaction.TransactionOutput{LockingScript: &data}
	tx := overlaytest.SpendingTx(t, txOutputs...)
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	body, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return overlay.TaggedBEEF{Beef: body, Topics: []string{"tm_neutral"}}, tx, beef
}

func TestTopicStorageHardeningSequenceKeepsLiveAndRebuiltTotalsEqual(t *testing.T) {
	eng, store := newTopicStorageSequenceEngine(t)
	first, firstTx, _ := topicStorageSequenceBEEF(t, 1, 1)
	if _, err := v3engine.Submit(t.Context(), eng, first, engine.SubmitModeCurrent, nil); err != nil {
		t.Fatal(err)
	}
	refused, _, _ := topicStorageSequenceBEEF(t, 2, 1)
	if _, err := v3engine.Submit(t.Context(), eng, refused, engine.SubmitModeCurrent, nil); !errors.Is(err, v3engine.ErrDeclaredStorageFull) {
		t.Fatalf("R6 refusal=%v", err)
	}
	size := mustStoredTopicSize(t, store, "tm_neutral")
	gate := newGASPTopicQuotaGate(store, int64(size.Bytes))
	if skip, err := gate.skip("tm_neutral", slog.Default()); err != nil || !skip {
		t.Fatalf("R8 skip=%t err=%v", skip, err)
	}
	firstOut := &transaction.Outpoint{Txid: *firstTx.TxID(), Index: 0}
	if err := store.DeleteOutput(t.Context(), firstOut, "tm_neutral"); err != nil {
		t.Fatalf("R10 delete: %v", err)
	}
	_, laterTx, laterBeef := topicStorageSequenceBEEF(t, 3, 2)
	if err := store.InsertOutputs(t.Context(), "tm_neutral", laterTx.TxID(), []uint32{0, 1}, nil, laterBeef, nil); err != nil {
		t.Fatal(err)
	}
	laterOut := &transaction.Outpoint{Txid: *laterTx.TxID(), Index: 0}
	consumer := &transaction.Outpoint{Txid: *firstTx.TxID(), Index: 0}
	if err := store.UpdateConsumedBy(t.Context(), laterOut, "tm_neutral", []*transaction.Outpoint{consumer}); err != nil {
		t.Fatalf("R11 consumed-by update: %v", err)
	}
	upgraded, _, _ := topicStorageSequenceBEEF(t, 4, 4)
	parsed, _, _, err := transaction.ParseBeef(upgraded.Beef)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateTransactionBEEF(t.Context(), laterTx.TxID(), parsed); err != nil {
		t.Fatalf("N1 BEEF update: %v", err)
	}
	live := mustStoredTopicSize(t, store, "tm_neutral")
	rebuilt, err := store.RebuildTopicSize(t.Context(), "tm_neutral")
	if err != nil || rebuilt != live {
		t.Fatalf("sequence live=%+v rebuilt=%+v err=%v", live, rebuilt, err)
	}
}
