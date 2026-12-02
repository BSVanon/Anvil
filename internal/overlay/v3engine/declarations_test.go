package v3engine

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/overlay/declared"
	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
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

func writeDeclaration(t *testing.T, dir, manager, service string) {
	t.Helper()
	data := `{"anvil_topic":1,"member_match":"exact","manager":"` + manager + `","service":"` + service + `","version":"1","documentation":"neutral","metadata":{"name":"neutral","shortDescription":"neutral"},"admission":{"scan":"all_outputs","rules":[{"name":"neutral","script":{"template":{"parts":[{"hex":"51"}]}},"captures":{},"checks":[],"admit":{"output":"self"}}],"spent_inputs":"remove"},"lookup":{"record":[],"indexes":[],"selectors":[],"combine":"and","require_selector":false,"exclusive":[],"order":{"mode":"primary_key"},"legacy":{"metadata":"omit"}}}`
	if err := os.WriteFile(filepath.Join(dir, manager+".json"), []byte(data), 0o640); err != nil {
		t.Fatal(err)
	}
}

func nilLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
