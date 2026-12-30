package store

import (
	"log/slog"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/errors"
	"github.com/syndtr/goleveldb/leveldb/opt"
)

// OpenWithRecover opens a LevelDB at path. If the database is corrupted
// (e.g. missing .ldb files after a crash), it attempts automatic recovery
// via RecoverFile before retrying. This prevents crash-loops after
// unclean shutdowns or kernel reboots.
func OpenWithRecover(path string, o *opt.Options) (*leveldb.DB, error) {
	db, _, err := OpenWithRecoveryStatus(path, o)
	return db, err
}

// OpenWithRecoveryStatus also reports whether recovery succeeded, for callers
// that need to detect potential data loss.
func OpenWithRecoveryStatus(path string, o *opt.Options, beforeRecover ...func() error) (*leveldb.DB, bool, error) {
	db, err := leveldb.OpenFile(path, o)
	if err == nil {
		return db, false, nil
	}

	if _, ok := err.(*errors.ErrCorrupted); !ok {
		return nil, false, err
	}

	slog.Warn("leveldb corrupted, attempting recovery", "error_class", errclass.ErrorClass(err))

	for _, prepare := range beforeRecover {
		if err := prepare(); err != nil {
			return nil, false, err
		}
	}
	db, err = leveldb.RecoverFile(path, o)
	if err != nil {
		slog.Error("leveldb recovery failed", "error_class", errclass.ErrorClass(err))
		return nil, false, err
	}

	slog.Info("leveldb recovered successfully")
	return db, true, nil
}
