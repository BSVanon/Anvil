package v3engine

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/syndtr/goleveldb/leveldb"
)

func TestConfiguredDeclaredManagerChecksQuotaBeforeReturningOutputs(t *testing.T) {
	dir := t.TempDir()
	data := declarationBytes("tm_alpha", "ls_alpha")
	if err := os.WriteFile(filepath.Join(dir, "tm_alpha.json"), data, 0o640); err != nil {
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
	if err := store.InsertAppliedTransaction(context.Background(), &overlay.AppliedTransaction{Topic: "tm_alpha", Txid: storedTx.TxID()}); err != nil {
		t.Fatal(err)
	}
	managers := make(map[string]engine.TopicManager)
	cfg := &Config{Storage: store, LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{}, TopicMaxBytes: 1}
	if err := addConfiguredTopics(cfg, nilLogger(), managers, make(map[string]engine.LookupService)); err != nil {
		t.Fatal(err)
	}
	beef, tx := quotaTestBeef(t, 2)
	instructions, err := managers["tm_alpha"].IdentifyAdmissibleOutputs(context.Background(), beef, tx.TxID(), nil)
	if !errors.Is(err, declaredlookup.ErrQuotaExceeded) || len(instructions.OutputsToAdmit) != 0 {
		t.Fatalf("instructions=%+v error=%v", instructions, err)
	}
}

type failingDirtyLookup struct {
	engine.LookupService
	db       *leveldb.DB
	dirtyKey []byte
	panics   bool
	callback string
}

func (f failingDirtyLookup) fail(callback string) error {
	if f.callback != callback {
		return nil
	}
	if f.panics {
		panic("index panic")
	}
	return errors.New("index write failed")
}

func (f failingDirtyLookup) OutputAdmittedByTopic(context.Context, *engine.OutputAdmittedByTopic) error {
	return f.fail(faultAdmitted)
}

func (f failingDirtyLookup) OutputSpent(context.Context, *engine.OutputSpent) error {
	return f.fail(faultSpent)
}

func (f failingDirtyLookup) OutputNoLongerRetainedInHistory(context.Context, *transaction.Outpoint, string) error {
	return f.fail(faultHistory)
}

func (f failingDirtyLookup) OutputEvicted(context.Context, *transaction.Outpoint) error {
	return f.fail(faultEvicted)
}

func (f failingDirtyLookup) MarkDirty() error { return f.db.Put(f.dirtyKey, []byte{1}, nil) }

func TestFailedOrPanickingIndexNotificationMarksNamespaceDirty(t *testing.T) {
	callbacks := map[string]func(countingLookup) error{
		faultAdmitted: func(lookup countingLookup) error {
			return lookup.OutputAdmittedByTopic(context.Background(), &engine.OutputAdmittedByTopic{Topic: "tm_test"})
		},
		faultSpent: func(lookup countingLookup) error {
			return lookup.OutputSpent(context.Background(), &engine.OutputSpent{Topic: "tm_test"})
		},
		faultHistory: func(lookup countingLookup) error {
			return lookup.OutputNoLongerRetainedInHistory(context.Background(), &transaction.Outpoint{}, "tm_test")
		},
		faultEvicted: func(lookup countingLookup) error {
			return lookup.OutputEvicted(context.Background(), &transaction.Outpoint{})
		},
	}
	for callback, invoke := range callbacks {
		for _, panics := range []bool{false, true} {
			t.Run(callback+"/"+map[bool]string{false: "error", true: "panic"}[panics], func(t *testing.T) {
				db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				key := []byte("namespace\x00d")
				registry := health.New()
				lookup := countingLookup{inner: failingDirtyLookup{db: db, dirtyKey: key, panics: panics, callback: callback}, reg: registry}
				func() {
					defer func() { _ = recover() }()
					_ = invoke(lookup)
				}()
				dirty, err := db.Has(key, nil)
				if err != nil || !dirty {
					t.Fatalf("dirty=%v error=%v", dirty, err)
				}
			})
		}
	}
}

func TestFingerprintFlipInvalidatesRetainedGeneration(t *testing.T) {
	dir := t.TempDir()
	writeDeclaration(t, dir, "tm_alpha", "ls_alpha")
	original, err := os.ReadFile(filepath.Join(dir, "tm_alpha.json"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := anvilstorage.New(db)
	boot := func() ([]declared.Loaded, map[string]bool) {
		var loaded []declared.Loaded
		var suggested map[string]bool
		cfg := &Config{Storage: store, LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{},
			OnDeclaredLoad: func(got []declared.Loaded, _ []declared.Refused, _ map[string]*declaredlookup.LookupService, warnings map[string]bool) {
				loaded, suggested = got, warnings
			},
		}
		if err := addConfiguredTopics(cfg, slog.New(slog.NewTextHandler(os.Stderr, nil)), make(map[string]engine.TopicManager), make(map[string]engine.LookupService)); err != nil {
			t.Fatal(err)
		}
		return loaded, suggested
	}
	loadedA, warnings := boot()
	if len(loadedA) != 1 || warnings["tm_alpha"] {
		t.Fatalf("A loaded=%v warnings=%v", loadedA, warnings)
	}
	namespaceA := DeclaredNamespace("tm_alpha", loadedA[0].Fingerprint)
	if err := db.Put([]byte(namespaceA+"\x00p:old"), []byte("old"), nil); err != nil {
		t.Fatal(err)
	}
	changed := append(append([]byte(nil), original...), '\n')
	if err := os.WriteFile(filepath.Join(dir, "tm_alpha.json"), changed, 0o640); err != nil {
		t.Fatal(err)
	}
	loadedB, warnings := boot()
	if len(loadedB) != 1 || loadedB[0].Fingerprint == loadedA[0].Fingerprint || warnings["tm_alpha"] {
		t.Fatalf("B loaded=%v warnings=%v", loadedB, warnings)
	}
	if complete, err := db.Has(declaredlookup.CompletionMarkerKey(namespaceA), nil); err != nil || complete {
		t.Fatalf("retained A complete=%v error=%v", complete, err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tm_alpha.json"), original, 0o640); err != nil {
		t.Fatal(err)
	}
	_, warnings = boot()
	if warnings["tm_alpha"] {
		t.Fatalf("restored A warnings=%v", warnings)
	}
	if complete, err := db.Has(declaredlookup.CompletionMarkerKey(namespaceA), nil); err != nil || !complete {
		t.Fatalf("rebuilt A complete=%v error=%v", complete, err)
	}
	if _, err := db.Get([]byte(namespaceA+"\x00p:old"), nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("obsolete row survived the rebuild: %v", err)
	}
}

func TestDirtyEmptyNamespaceStillSuggestsReindex(t *testing.T) {
	dir := t.TempDir()
	writeDeclaration(t, dir, "tm_alpha", "ls_alpha")
	loaded, refused := declared.LoadDir(dir, nil)
	if len(loaded) != 1 || len(refused) != 0 {
		t.Fatalf("loaded=%v refused=%v", loaded, refused)
	}
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	namespace := DeclaredNamespace("tm_alpha", loaded[0].Fingerprint)
	cfg := &Config{Storage: anvilstorage.New(db), LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{}}
	if err := addConfiguredTopics(cfg, nilLogger(), make(map[string]engine.TopicManager), make(map[string]engine.LookupService)); err != nil {
		t.Fatal(err)
	}
	if err := db.Put([]byte(namespace+"\x00d"), []byte{1}, nil); err != nil {
		t.Fatal(err)
	}
	var suggested map[string]bool
	cfg.OnDeclaredLoad = func(_ []declared.Loaded, _ []declared.Refused, _ map[string]*declaredlookup.LookupService, got map[string]bool) {
		suggested = got
	}
	if err := addConfiguredTopics(cfg, nilLogger(), make(map[string]engine.TopicManager), make(map[string]engine.LookupService)); err != nil {
		t.Fatal(err)
	}
	if !suggested["tm_alpha"] {
		t.Fatalf("suggestions=%v", suggested)
	}
}
