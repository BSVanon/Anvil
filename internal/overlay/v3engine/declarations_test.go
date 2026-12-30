package v3engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredadmission "github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

func TestDeclaredNamespaceDoesNotOverlapLookupFamilies(t *testing.T) {
	// Every existing lookup family is colon-terminated.  The declaration
	// namespace is intentionally node-owned and cannot be named by JSON.
	prefixes := anvilstorage.KeyPrefixes()
	prefixes = append(prefixes,
		"ship:", "slap:", "so2:",
		"lk_uhrp:", "lk_dexswap:", "lk_ordlock:", "lk_ordlockbuy:",
		"lk_users:", "lk_identity:", "lk_kvstore:", "lk_messagebox:",
		"lk_ship:", "lk_slap:",
	)
	for _, prefix := range prefixes {
		if strings.HasPrefix(declaredNamespacePrefix, prefix) || strings.HasPrefix(prefix, declaredNamespacePrefix) {
			t.Fatalf("declared namespace %q overlaps %q", declaredNamespacePrefix, prefix)
		}
	}
}

func TestOverlayStoragePrefixesArePairwiseDisjoint(t *testing.T) {
	prefixes := anvilstorage.KeyPrefixes()
	prefixes = append(prefixes,
		"ovl:", "ship:", "slap:", "so2:",
		"lk_uhrp:", "lk_dexswap:", "lk_ordlock:", "lk_ordlockbuy:",
		"lk_users:", "lk_identity:", "lk_kvstore:", "lk_messagebox:",
		"lk_ship:", "lk_slap:", declaredNamespacePrefix,
	)
	for i, left := range prefixes {
		for _, right := range prefixes[i+1:] {
			if strings.HasPrefix(left, right) || strings.HasPrefix(right, left) {
				t.Fatalf("overlay database prefixes overlap: %q and %q", left, right)
			}
		}
	}
}

func TestDeclaredNamespacesSeparateManagersAndFingerprints(t *testing.T) {
	managers := []string{"tm_a", "tm_alpha", "tm_alpha_beta", "tm_z"}
	for i, left := range managers {
		if strings.Contains(left, ":") || !declared.IsManagerName(left) {
			t.Fatalf("invalid test manager %q", left)
		}
		for _, right := range managers[i+1:] {
			leftLookup := append([]byte(DeclaredNamespace(left, strings.Repeat("a", 64))), 0)
			rightLookup := append([]byte(DeclaredNamespace(right, strings.Repeat("a", 64))), 0)
			if bytes.HasPrefix(leftLookup, rightLookup) || bytes.HasPrefix(rightLookup, leftLookup) {
				t.Fatalf("manager namespaces overlap: %q and %q", leftLookup, rightLookup)
			}
		}
	}
	if DeclaredNamespace("tm_a", strings.Repeat("a", 64)) == DeclaredNamespace("tm_a", strings.Repeat("b", 64)) {
		t.Fatal("edited declaration reused its prior namespace")
	}
}

func TestDeclaredBootClearsOrphansWithoutStoredOutputs(t *testing.T) {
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
	orphan := []byte(namespace + "\x00i:orphan")
	if err := db.Put(orphan, []byte("value"), nil); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{Storage: anvilstorage.New(db), LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{}}
	services := make(map[string]engine.LookupService)
	if err := addConfiguredTopics(cfg, nilLogger(), make(map[string]engine.TopicManager), services); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Get(orphan, nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("orphan survived the empty rebuild: %v", err)
	}
	if complete, err := services["ls_alpha"].(*declaredlookup.LookupService).IsComplete(); err != nil || !complete {
		t.Fatalf("complete=%t err=%v", complete, err)
	}
}

func TestDeleteDeclaredNamespacesIsBoundedAndPreservesOtherFamilies(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	batch := new(leveldb.Batch)
	for i := 0; i < declaredDeleteBatch+17; i++ {
		batch.Put([]byte(DeclaredNamespace("tm_alpha", "old")+"\x00p:"+string(rune(i))), []byte{byte(i)})
	}
	preserved := map[string][]byte{
		DeclaredNamespace("tm_alpha", "current") + "\x00p:x": {1},
		DeclaredNamespace("tm_beta", "old") + "\x00p:x":      {2},
		"lk_uhrp:x": {3}, "ovl3:tm_alpha:x": {4},
	}
	for key, value := range preserved {
		batch.Put([]byte(key), value)
	}
	if err := db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	if err := DeleteDeclaredNamespaces(context.Background(), db, "tm_alpha", "current"); err != nil {
		t.Fatal(err)
	}
	iter := db.NewIterator(util.BytesPrefix([]byte(DeclaredNamespace("tm_alpha", "old"))), nil)
	if iter.First() {
		t.Fatalf("old namespace key remains: %q", iter.Key())
	}
	iter.Release()
	for key, want := range preserved {
		got, err := db.Get([]byte(key), nil)
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("preserved key %q = %x, %v; want %x", key, got, err, want)
		}
	}
}

func TestInterruptedDeleteRemovesUsageBeforeRecords(t *testing.T) {
	db, err := leveldb.OpenFile(t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	namespace := DeclaredNamespace("tm_alpha", "old")
	batch := new(leveldb.Batch)
	for i := 0; i < declaredDeleteBatch+11; i++ {
		batch.Put([]byte(fmt.Sprintf("%s\x00p:%04d", namespace, i)), []byte("record"))
	}
	usageKey := []byte(namespace + "\x00u")
	var stale [8]byte
	binary.BigEndian.PutUint64(stale[:], 1<<30)
	batch.Put(usageKey, stale[:])
	if err := db.Write(batch, nil); err != nil {
		t.Fatal(err)
	}
	ctx := &cancelAfterChecks{after: declaredDeleteBatch - 1}
	if err := DeleteDeclaredNamespaces(ctx, db, "tm_alpha", ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("delete error=%v, want cancellation", err)
	}
	if _, err := db.Get(usageKey, nil); !errors.Is(err, leveldb.ErrNotFound) {
		t.Fatalf("usage key error=%v, want absent after first batch", err)
	}
	var remaining int64
	iter := db.NewIterator(util.BytesPrefix([]byte(namespace+"\x00p:")), nil)
	for iter.Next() {
		remaining += int64(len(iter.Key()) + len(iter.Value()))
	}
	if err := iter.Error(); err != nil {
		iter.Release()
		t.Fatal(err)
	}
	iter.Release()
	declaration, err := declared.Parse(declarationBytes("tm_alpha", "ls_alpha"))
	if err != nil {
		t.Fatal(err)
	}
	service, err := declaredlookup.New(declaration, db, declaredadmission.NewTopicManager(declaration, nilLogger()), declaredlookup.Options{Namespace: namespace})
	if err != nil {
		t.Fatal(err)
	}
	if service.StoredBytes() != remaining {
		t.Fatalf("reopened bytes=%d, want remaining records=%d", service.StoredBytes(), remaining)
	}
}

func TestDeclaredLookupFailureRefusesOnlyThatDeclaration(t *testing.T) {
	dir := t.TempDir()
	writeDeclaration(t, dir, "tm_alpha", "ls_alpha")
	writeDeclaration(t, dir, "tm_beta", "ls_beta")
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	previous := newDeclaredLookup
	newDeclaredLookup = func(d *declared.Declaration, db *leveldb.DB, extractor declaredlookup.Extractor, options declaredlookup.Options) (*declaredlookup.LookupService, error) {
		if d.Manager == "tm_alpha" {
			return nil, errors.New("injected")
		}
		return previous(d, db, extractor, options)
	}
	t.Cleanup(func() { newDeclaredLookup = previous })
	var bootRefused []declared.Refused
	cfg := &Config{
		Storage: anvilstorage.New(db), LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{},
		OnDeclaredLoad: func(_ []declared.Loaded, refused []declared.Refused, _ map[string]*declaredlookup.LookupService, _ map[string]bool) {
			bootRefused = refused
		},
	}
	managers := make(map[string]engine.TopicManager)
	services := make(map[string]engine.LookupService)
	if err := addConfiguredTopics(cfg, nilLogger(), managers, services); err != nil {
		t.Fatal(err)
	}
	if managers["tm_alpha"] != nil || services["ls_alpha"] != nil || managers["tm_beta"] == nil || services["ls_beta"] == nil {
		t.Fatalf("managers=%v services=%v", managers, services)
	}
	if len(bootRefused) != 1 || bootRefused[0].File != "tm_alpha.json" || string(bootRefused[0].Code) != declaredLookupInitCode {
		t.Fatalf("boot refused = %+v", bootRefused)
	}
}

func TestEmptyFingerprintNamespaceWithStoredOutputsSuggestsReindex(t *testing.T) {
	dir := t.TempDir()
	writeDeclaration(t, dir, "tm_alpha", "ls_alpha")
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := anvilstorage.New(db)
	var txid chainhash.Hash
	txid[0] = 1
	if err := store.InsertOutputs(context.Background(), "tm_alpha", &txid, []uint32{0}, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	var suggested map[string]bool
	cfg := &Config{
		Storage: store, LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{},
		OnDeclaredLoad: func(_ []declared.Loaded, _ []declared.Refused, _ map[string]*declaredlookup.LookupService, got map[string]bool) {
			suggested = got
		},
	}
	if err := addConfiguredTopics(cfg, nilLogger(), make(map[string]engine.TopicManager), make(map[string]engine.LookupService)); err != nil {
		t.Fatal(err)
	}
	if !suggested["tm_alpha"] {
		t.Fatalf("reindex suggestions = %v", suggested)
	}
}

func TestUsageKeyWithoutPrimaryRecordsSuggestsReindex(t *testing.T) {
	for _, test := range []struct {
		name  string
		value []byte
	}{
		{name: "malformed", value: []byte{1, 2, 3}},
		{name: "stale eight byte", value: func() []byte {
			var value [8]byte
			binary.BigEndian.PutUint64(value[:], 1<<30)
			return value[:]
		}()},
	} {
		t.Run(test.name, func(t *testing.T) {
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
			store := anvilstorage.New(db)
			var txid chainhash.Hash
			txid[0] = 1
			if err := store.InsertOutputs(context.Background(), "tm_alpha", &txid, []uint32{0}, nil, nil, nil); err != nil {
				t.Fatal(err)
			}
			if err := store.InsertAppliedTransaction(context.Background(), &overlay.AppliedTransaction{Topic: "tm_alpha", Txid: &txid}); err != nil {
				t.Fatal(err)
			}
			namespace := DeclaredNamespace("tm_alpha", loaded[0].Fingerprint)
			usageKey := []byte(namespace + "\x00u")
			if err := db.Put(usageKey, test.value, nil); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			var suggested map[string]bool
			cfg := &Config{
				Storage: store, LookupDB: db, DeclaredDir: dir, BuiltinTopics: []string{},
				OnDeclaredLoad: func(_ []declared.Loaded, _ []declared.Refused, _ map[string]*declaredlookup.LookupService, got map[string]bool) {
					suggested = got
				},
			}
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			if err := addConfiguredTopics(cfg, logger, make(map[string]engine.TopicManager), make(map[string]engine.LookupService)); err != nil {
				t.Fatal(err)
			}
			if !suggested["tm_alpha"] || !strings.Contains(logs.String(), "code=declared_rebuild_incomplete") {
				t.Fatalf("suggestions=%v logs=%q", suggested, logs.String())
			}
			if _, err := db.Get(usageKey, nil); !errors.Is(err, leveldb.ErrNotFound) {
				t.Fatalf("usage key error=%v, want recovered deletion", err)
			}
		})
	}
}

func writeDeclaration(t *testing.T, dir, manager, service string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, manager+".json"), declarationBytes(manager, service), 0o640); err != nil {
		t.Fatal(err)
	}
}

func declarationBytes(manager, service string) []byte {
	data := `{"anvil_topic":1,"member_match":"exact","manager":"` + manager + `","service":"` + service + `","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{"scan":"all_outputs","rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"51"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"remove"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`
	return []byte(data)
}

func nilLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

type cancelAfterChecks struct {
	calls int
	after int
}

func (c *cancelAfterChecks) Deadline() (time.Time, bool) { return time.Time{}, false }
func (c *cancelAfterChecks) Done() <-chan struct{}       { return nil }
func (c *cancelAfterChecks) Err() error {
	c.calls++
	if c.calls > c.after {
		return context.Canceled
	}
	return nil
}
func (*cancelAfterChecks) Value(any) any { return nil }
