package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/syndtr/goleveldb/leveldb"
)

func openLegacyMigrationDB(t *testing.T) *leveldb.DB {
	t.Helper()
	db, err := leveldb.OpenFile(filepath.Join(t.TempDir(), "db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func legacyKey(topic string, seed byte, vout int) string {
	return fmt.Sprintf("ovl:%s:%s:%d", topic, strings.Repeat(fmt.Sprintf("%02x", seed), 32), vout)
}

func putLegacy(t *testing.T, db *leveldb.DB, key, value string) {
	t.Helper()
	if err := db.Put([]byte(key), []byte(value), nil); err != nil {
		t.Fatal(err)
	}
}

func hasKey(t *testing.T, db *leveldb.DB, key string) bool {
	t.Helper()
	ok, err := db.Has([]byte(key), nil)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func v3Key(topic string, seed byte, vout int) string {
	return strings.Replace(legacyKey(topic, seed, vout), "ovl:", "ovl3:", 1)
}

func legacyValue(seed byte, topic string) string {
	return fmt.Sprintf(`{"txid":"%s","vout":0,"topic":%q,"outputScript":"AGo=","satoshis":1}`,
		strings.Repeat(fmt.Sprintf("%02x", seed), 32), topic)
}

// A legacy record that cannot be parsed is skipped and counted: boot
// continues, the readable record is migrated, and the completion marker is
// set.
func TestAutoMigrateLegacyOverlayKeys_UnparseableRecordsAreSkippedNotFatal(t *testing.T) {
	db := openLegacyMigrationDB(t)
	putLegacy(t, db, legacyKey("tm_uhrp", 0x11, 0), legacyValue(0x11, "tm_uhrp"))
	putLegacy(t, db, legacyKey("tm_uhrp", 0x22, 0), "{not json")
	putLegacy(t, db, "ovl:bogus", "{}")

	var starts []string
	err := autoMigrateLegacyOverlayKeys(db, nil, false, func(name string) error {
		starts = append(starts, name)
		return nil
	})
	if err != nil {
		t.Fatalf("an unparseable legacy record stopped the boot: %v", err)
	}
	if len(starts) != 1 || starts[0] != legacyOverlayMigration {
		t.Fatalf("migration starts = %v, want one", starts)
	}
	if !hasKey(t, db, v3Key("tm_uhrp", 0x11, 0)) {
		t.Fatal("the readable legacy record was not migrated")
	}
	if hasKey(t, db, v3Key("tm_uhrp", 0x22, 0)) {
		t.Fatal("an unparseable legacy record was migrated")
	}
	if !hasKey(t, db, legacyKey("tm_uhrp", 0x22, 0)) || !hasKey(t, db, "ovl:bogus") {
		t.Fatal("an unparseable legacy record was deleted")
	}
	if done, err := anvilstorage.LegacyMigrationDone(db); err != nil || !done {
		t.Fatalf("completion marker = %v, %v; want set", done, err)
	}
}

// After the migration, a prune or eviction that leaves fewer ovl3: than ovl:
// keys must not make the next boot re-create the removed record, and the
// start marker is not recorded again.
func TestAutoMigrateLegacyOverlayKeys_PrunedRecordIsNotResurrected(t *testing.T) {
	db := openLegacyMigrationDB(t)
	for seed := byte(1); seed <= 3; seed++ {
		putLegacy(t, db, legacyKey("tm_uhrp", seed, 0), legacyValue(seed, "tm_uhrp"))
	}
	starts := 0
	record := func(string) error { starts++; return nil }
	if err := autoMigrateLegacyOverlayKeys(db, nil, false, record); err != nil {
		t.Fatal(err)
	}
	if starts != 1 {
		t.Fatalf("first boot recorded %d migration starts, want 1", starts)
	}
	for seed := byte(1); seed <= 3; seed++ {
		if !hasKey(t, db, v3Key("tm_uhrp", seed, 0)) {
			t.Fatalf("record %d was not migrated", seed)
		}
	}

	// Prune two records, as `anvil topic prune` or eviction would.
	for _, seed := range []byte{1, 2} {
		if err := db.Delete([]byte(v3Key("tm_uhrp", seed, 0)), nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := autoMigrateLegacyOverlayKeys(db, nil, false, record); err != nil {
		t.Fatal(err)
	}
	for _, seed := range []byte{1, 2} {
		if hasKey(t, db, v3Key("tm_uhrp", seed, 0)) {
			t.Fatalf("pruned record %d was re-created from its legacy key", seed)
		}
	}
	if starts != 1 {
		t.Fatalf("second boot recorded the migration start again: %d starts", starts)
	}
}

// A store that already booted a v3.9 engine but has no completion marker (it
// predates the marker) is not migrated again even when its ovl3: count is
// below the legacy count; the marker is set for good.
func TestAutoMigrateLegacyOverlayKeys_PreMarkerV39StoreIsNotMigrated(t *testing.T) {
	db := openLegacyMigrationDB(t)
	putLegacy(t, db, legacyKey("tm_uhrp", 0x11, 0), legacyValue(0x11, "tm_uhrp"))
	putLegacy(t, db, "opv3:state", "\x01")

	starts := 0
	if err := autoMigrateLegacyOverlayKeys(db, nil, false, func(string) error { starts++; return nil }); err != nil {
		t.Fatal(err)
	}
	if starts != 0 || hasKey(t, db, v3Key("tm_uhrp", 0x11, 0)) {
		t.Fatalf("a v3.9 store was migrated (starts=%d)", starts)
	}
	if done, err := anvilstorage.LegacyMigrationDone(db); err != nil || !done {
		t.Fatalf("completion marker = %v, %v; want set", done, err)
	}
}
