package main

import (
	"path/filepath"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
)

// TestAutoMigrateLegacyOverlayKeys_NoLegacyData verifies a fresh
// install (no `ovl:` keys at all) is a clean no-op. This is the
// most-common path on a freshly-deployed v3 node.
func TestAutoMigrateLegacyOverlayKeys_NoLegacyData(t *testing.T) {
	dir := t.TempDir()
	db, err := leveldb.OpenFile(filepath.Join(dir, "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	starts := 0
	if err := autoMigrateLegacyOverlayKeys(db, nil, false, func(string) error { starts++; return nil }); err != nil {
		t.Fatalf("expected nil error on fresh install, got: %v", err)
	}
	if starts != 0 {
		t.Fatalf("fresh store recorded %d migration starts", starts)
	}
}

// TestAutoMigrateLegacyOverlayKeys_AlreadyMigrated verifies a node
// where both legacy `ovl:` and v3 `ovl3:` keys exist with v3Count >=
// legacyCount is a clean no-op (the migration has already happened).
// This is the steady-state path on a properly-upgraded v3 node.
func TestAutoMigrateLegacyOverlayKeys_AlreadyMigrated(t *testing.T) {
	dir := t.TempDir()
	db, err := leveldb.OpenFile(filepath.Join(dir, "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Three legacy keys + three v3 keys → counts match → skip migrate.
	for _, k := range []string{
		"ovl:tm_uhrp:txid1:0",
		"ovl:tm_uhrp:txid2:0",
		"ovl:tm_uhrp:txid3:0",
		"ovl3:tm_uhrp:txid1:0",
		"ovl3:tm_uhrp:txid2:0",
		"ovl3:tm_uhrp:txid3:0",
	} {
		if err := db.Put([]byte(k), []byte("x"), nil); err != nil {
			t.Fatal(err)
		}
	}

	starts := 0
	if err := autoMigrateLegacyOverlayKeys(db, nil, false, func(string) error { starts++; return nil }); err != nil {
		t.Fatalf("expected nil error on already-migrated, got: %v", err)
	}
	if starts != 0 {
		t.Fatalf("already-migrated store recorded %d migration starts", starts)
	}
}
