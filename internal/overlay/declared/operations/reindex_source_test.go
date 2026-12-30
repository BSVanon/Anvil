package operations

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/overlaytest"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/script"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestReindexSourceReproducesLiveNamespaceForRetainAndRemove(t *testing.T) {
	for _, spentInputs := range []string{"retain", "remove"} {
		t.Run(spentInputs, func(t *testing.T) {
			declaration, err := declared.Parse(neutralDeclaration(spentInputs))
			if err != nil {
				t.Fatal(err)
			}
			db, err := leveldb.OpenFile(t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			store := anvilstorage.New(db)
			now := time.Unix(1_700_000_000, 0)
			store.SetClock(func() time.Time { return now })
			manager := admission.NewTopicManager(declaration)
			service, err := declaredlookup.New(declaration, db, manager, declaredlookup.Options{
				Namespace: "source-test", Now: func() time.Time { return now.Add(time.Hour) },
				AdmissionTime: store.StoredOutputAdmissionTime,
			})
			if err != nil {
				t.Fatal(err)
			}
			tx, atomic := reindexTransaction(t, 2)
			if err := store.InsertOutputs(context.Background(), declaration.Manager, tx.TxID(), []uint32{0, 1}, nil, mustBeef(t, tx), nil); err != nil {
				t.Fatal(err)
			}
			for _, vout := range []uint32{0, 1} {
				if err := service.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{Topic: declaration.Manager, OutputIndex: vout, AtomicBEEF: atomic}); err != nil {
					t.Fatal(err)
				}
			}
			op := &transaction.Outpoint{Txid: *tx.TxID(), Index: 0}
			spender := *tx.TxID()
			spender[0] ^= 1
			if err := store.MarkUTXOsAsSpent(context.Background(), []*transaction.Outpoint{op}, declaration.Manager, &spender); err != nil {
				t.Fatal(err)
			}
			if err := service.OutputSpent(context.Background(), &engine.OutputSpent{Topic: declaration.Manager, Outpoint: op}); err != nil {
				t.Fatal(err)
			}
			if err := service.MarkComplete(); err != nil {
				t.Fatal(err)
			}
			want := namespaceBytes(t, db, []byte("source-test\x00"))
			source, err := NewReindexSource(store, declaration)
			if err != nil {
				t.Fatal(err)
			}
			if err := service.Reindex(context.Background(), source); err != nil {
				t.Fatal(err)
			}
			if got := namespaceBytes(t, db, []byte("source-test\x00")); !bytes.Equal(got, want) {
				t.Fatalf("reindexed namespace differs\n got %x\nwant %x", got, want)
			}
		})
	}
}

func TestReindexSourceStreamsMoreThanOnePage(t *testing.T) {
	declaration, err := declared.Parse(neutralDeclaration("retain"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := anvilstorage.New(db)
	tx, _ := reindexTransaction(t, anvilstorage.MaxTopicOutputPage+1)
	outputs := make([]uint32, anvilstorage.MaxTopicOutputPage+1)
	for i := range outputs {
		outputs[i] = uint32(i)
	}
	if err := store.InsertOutputs(context.Background(), declaration.Manager, tx.TxID(), outputs, nil, mustBeef(t, tx), nil); err != nil {
		t.Fatal(err)
	}
	source, err := NewReindexSource(store, declaration)
	if err != nil {
		t.Fatal(err)
	}
	count := 0
	for {
		_, ok, err := source.Next(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		count++
	}
	if count != len(outputs) {
		t.Fatalf("streamed %d outputs, want %d", count, len(outputs))
	}
}

func TestReindexSourceSkipsDamagedBEEFAndIndexesValidOutput(t *testing.T) {
	declaration, err := declared.Parse(neutralDeclaration("retain"))
	if err != nil {
		t.Fatal(err)
	}
	reindex := func(withDamaged bool) ([]byte, int, int) {
		db, err := leveldb.OpenFile(t.TempDir(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		store := anvilstorage.New(db)
		valid, _ := reindexTransaction(t, 1)
		valid.LockTime = 1
		if err := store.InsertOutputs(t.Context(), declaration.Manager, valid.TxID(), []uint32{0}, nil, mustBeef(t, valid), nil); err != nil {
			t.Fatal(err)
		}
		if withDamaged {
			damaged, _ := reindexTransaction(t, 1)
			damaged.LockTime = 2
			if err := store.InsertOutputs(t.Context(), declaration.Manager, damaged.TxID(), []uint32{0}, nil, mustBeef(t, damaged), nil); err != nil {
				t.Fatal(err)
			}
			overlaytest.DamageStoredBEEFForTransaction(t, db, damaged.TxID())
		}
		manager := admission.NewTopicManager(declaration)
		service, err := declaredlookup.New(declaration, db, manager, declaredlookup.Options{Namespace: "damaged-source-test"})
		if err != nil {
			t.Fatal(err)
		}
		source, err := NewReindexSource(store, declaration)
		if err != nil {
			t.Fatal(err)
		}
		counted := &countingReindexSource{source: source}
		if err := service.Reindex(t.Context(), counted); err != nil {
			t.Fatal(err)
		}
		return namespaceBytes(t, db, []byte("damaged-source-test\x00")), source.Skipped(), counted.yielded
	}

	want, _, _ := reindex(false)
	got, skipped, yielded := reindex(true)
	if skipped != 1 {
		t.Fatalf("skipped=%d, want 1", skipped)
	}
	if yielded != 1 {
		t.Fatalf("indexed valid outputs=%d, want 1", yielded)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("valid reindex changed by damaged record\n got %x\nwant %x", got, want)
	}
}

type countingReindexSource struct {
	source  *ReindexSource
	yielded int
}

func (s *countingReindexSource) Next(ctx context.Context) (declaredlookup.ReindexItem, bool, error) {
	item, ok, err := s.source.Next(ctx)
	if ok {
		s.yielded++
	}
	return item, ok, err
}

func reindexTransaction(t *testing.T, outputs int) (*transaction.Transaction, []byte) {
	t.Helper()
	locking := script.Script{0x51}
	txOutputs := make([]*transaction.TransactionOutput, outputs)
	for i := range txOutputs {
		txOutputs[i] = &transaction.TransactionOutput{LockingScript: &locking, Satoshis: 0}
	}
	tx := overlaytest.SpendingTx(t, txOutputs...)
	beef := mustBeef(t, tx)
	atomic, err := beef.AtomicBytes(tx.TxID())
	if err != nil {
		t.Fatal(err)
	}
	return tx, atomic
}

func mustBeef(t *testing.T, tx *transaction.Transaction) *transaction.Beef {
	t.Helper()
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		t.Fatal(err)
	}
	return beef
}

func namespaceBytes(t *testing.T, db *leveldb.DB, prefix []byte) []byte {
	t.Helper()
	iter := db.NewIterator(util.BytesPrefix(prefix), nil)
	defer iter.Release()
	var result []byte
	for iter.Next() {
		result = append(result, iter.Key()...)
		result = append(result, 0xff)
		result = append(result, iter.Value()...)
		result = append(result, 0xfe)
	}
	if err := iter.Error(); err != nil {
		t.Fatal(err)
	}
	return result
}
