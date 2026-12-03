package main

import (
	"context"
	"fmt"
	"log/slog"

	anvilstorage "github.com/BSVanon/Anvil/internal/overlay/storage"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/util"
)

const legacyOverlayMigration = "legacy-overlay-v2-to-v3"

// autoMigrateLegacyOverlayKeys upgrades legacy overlay records before the v3
// engine starts. Fresh and already-migrated stores are left untouched.
//
// The migration runs once per store. A durable completion marker, not a
// comparison of key counts, says it has run, so a prune or eviction that
// later drops the ovl3: count below the legacy count never re-creates a
// removed record from the legacy ovl: keys. A store without the marker is
// treated as already migrated when it holds a v3.9 provenance boot state or
// at least as many ovl3: as ovl: keys (every node that booted an earlier v3
// release passed that check), and the marker is set so the answer is fixed.
//
// A legacy record that cannot be parsed is skipped and counted, never fatal:
// it stays where it is, and `anvil overlay-migrate -v` lists it. The start
// marker, which blocks an automatic rollback, is recorded only on the boot
// that runs the migration.
func autoMigrateLegacyOverlayKeys(db *leveldb.DB, logger *slog.Logger, closed bool, started ...func(string) error) error {
	legacyCount := countKeysWithPrefix(db, "ovl:")
	if legacyCount == 0 {
		return nil
	}
	done, err := anvilstorage.LegacyMigrationDone(db)
	if err != nil {
		return err
	}
	if done {
		return nil
	}
	booted, err := anvilstorage.HasProvenanceBootState(db)
	if err != nil {
		return err
	}
	v3Count := countKeysWithPrefix(db, "ovl3:")
	if booted || v3Count >= legacyCount {
		return anvilstorage.MarkLegacyMigrationDone(db)
	}
	if len(started) > 0 && started[0] != nil {
		if err := started[0](legacyOverlayMigration); err != nil {
			return fmt.Errorf("record overlay migration start: %w", err)
		}
	}

	if logger != nil {
		logger.Info("v3 detected legacy v2 overlay data — running one-shot migration",
			"legacy_keys", legacyCount,
			"v3_keys_present", v3Count)
	}

	opts := anvilstorage.MigrateOptions{
		LookupBackfiller: makeLookupBackfiller(db, false),
		Closed:           closed,
	}
	if logger != nil {
		opts.Logger = func(format string, a ...any) {
			logger.Info("auto-migrate", "line", fmt.Sprintf(format, a...))
		}
	}
	stats, err := anvilstorage.Migrate(context.Background(), db, opts)
	if err != nil {
		return fmt.Errorf("storage.Migrate: %w", err)
	}
	if err := anvilstorage.MarkLegacyMigrationDone(db); err != nil {
		return err
	}
	if logger != nil {
		if stats.UnparseableLegacy > 0 || stats.UnparseableKey > 0 {
			logger.Warn("v3 auto-migration skipped unparseable legacy records; run `anvil overlay-migrate -v` to list them",
				"unparseable_values", stats.UnparseableLegacy,
				"unparseable_keys", stats.UnparseableKey)
		}
		logger.Info("v3 auto-migration complete",
			"migrated", stats.Migrated,
			"already_migrated", stats.AlreadyMigrated,
			"skipped_unparseable", stats.UnparseableLegacy+stats.UnparseableKey,
			"lookup_backfilled", stats.LookupBackfilled,
			"lookup_backfill_errors", stats.LookupBackfillErrors)
	}
	return nil
}

func countKeysWithPrefix(db *leveldb.DB, prefix string) int {
	if db == nil {
		return 0
	}
	iter := db.NewIterator(util.BytesPrefix([]byte(prefix)), nil)
	defer iter.Release()
	count := 0
	for iter.Next() {
		count++
	}
	return count
}
