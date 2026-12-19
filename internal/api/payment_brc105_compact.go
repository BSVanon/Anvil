package api

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// syncBRC105Directory fsyncs dir so a created or renamed file's directory
// entry is durable.
func syncBRC105Directory(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if closeErr := d.Close(); err == nil {
		err = closeErr
	}
	return err
}

// compactLocked rewrites the journal with only the live entries. The old file
// stays the journal, open and appendable, until the rename has replaced it, so
// every failure before the rename leaves the store exactly as it was: a failed
// compaction is retried by the next timer tick or append and never makes the
// store unavailable. Only a failure to reopen the journal after the rename
// does (the old handle then points at an unlinked file).
func (s *brc105PrefixStore) compactLocked(now time.Time) error {
	s.pruneExpired(now)
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".payment-prefixes-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.WriteString(brc105PrefixHeader); err != nil {
		_ = tmp.Close()
		return err
	}
	for prefix, entry := range s.entries {
		issued := brc105PrefixRecord{Op: "issue", Prefix: prefix, Expires: entry.expires.UnixNano(), Identity: entry.identity,
			Price: entry.bound.price, Scope: entry.bound.scope}
		for _, rec := range []brc105PrefixRecord{issued, {Op: "claim", Prefix: prefix, TxID: entry.txid}} {
			if rec.Op == "claim" && !entry.used {
				continue
			}
			payload, marshalErr := json.Marshal(rec)
			if marshalErr != nil {
				_ = tmp.Close()
				return marshalErr
			}
			if _, err := tmp.WriteString(hex.EncodeToString(crc32Bytes(payload)) + " " + string(payload) + "\n"); err != nil {
				_ = tmp.Close()
				return err
			}
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := s.renameFile(tmpName, s.path); err != nil {
		return err
	}
	dirErr := s.syncDir(filepath.Dir(s.path))
	f, err := os.OpenFile(s.path, os.O_RDWR|os.O_APPEND, 0o600)
	if err != nil {
		s.unavailable = true
		return err
	}
	_ = s.file.Close()
	s.file = f
	info, err := f.Stat()
	if err != nil {
		s.unavailable = true
		return err
	}
	s.fileBytes = info.Size()
	s.appends, s.dirty = 0, false
	if dirErr != nil {
		return fmt.Errorf("sync BRC-105 prefix directory: %w", dirErr)
	}
	return nil
}
