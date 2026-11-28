package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/BSVanon/Anvil/internal/releasechain"
)

const publishSidecarDirectory = "publish-transactions"

type journalStorage struct {
	syncDir       func(string) error
	syncParentDir func(string) error
	fault         func(string, string) error
}

func newJournalStorage() *journalStorage {
	return &journalStorage{syncDir: syncPublishDirectory, syncParentDir: syncPublishDirectory}
}

func (s *journalStorage) fail(point, path string) error {
	if s != nil && s.fault != nil {
		return s.fault(point, path)
	}
	return nil
}

func (s *journalStorage) sync(path string) error {
	if err := s.fail("sync-directory", path); err != nil {
		return err
	}
	if s == nil || s.syncDir == nil {
		return syncPublishDirectory(path)
	}
	return s.syncDir(path)
}

func (s *journalStorage) syncParent(path string) error {
	if err := s.fail("sync-parent-directory", path); err != nil {
		return err
	}
	if s == nil || s.syncParentDir == nil {
		return syncPublishDirectory(path)
	}
	return s.syncParentDir(path)
}

func sidecarPath(dir, txid string) string {
	return filepath.Join(dir, txid+".ef")
}

func (s *journalStorage) writeSidecars(dir string, built *releasechain.BuildResult) error {
	for _, tx := range built.Transactions {
		ef, err := hex.DecodeString(tx.EFHex)
		if err != nil {
			return err
		}
		if int64(len(ef)) > releasechain.MaxJournalSidecarData {
			return fmt.Errorf("transaction %s EF exceeds the sidecar cap", releasechain.BoundedQuote(tx.Txid))
		}
		if err := s.writeOnce(sidecarPath(dir, tx.Txid), ef); err != nil {
			return fmt.Errorf("write transaction sidecar: %w", err)
		}
	}
	return nil
}

func (s *journalStorage) writeOnce(path string, raw []byte) error {
	if existing, err := readRegularCapped(path, len(raw)); err == nil {
		if !bytes.Equal(existing, raw) {
			return fmt.Errorf("existing sidecar %s has different bytes", path)
		}
		return s.sync(filepath.Dir(path))
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.atomicWrite(path, raw, false)
}

func (s *journalStorage) writeJournal(path string, journal *publishJournal, macKey []byte) error {
	if err := sealJournal(journal, macKey); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(journal, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := s.atomicWrite(path, raw, true); err != nil {
		return err
	}
	return nil
}

func (s *journalStorage) atomicWrite(path string, raw []byte, replace bool) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".publish-write-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	renamed := false
	defer func() {
		_ = tmp.Close()
		if !renamed {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0600); err != nil {
		return err
	}
	if err := s.fail("write-file", path); err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if !replace {
		if existing, err := readRegularCapped(path, len(raw)); err == nil {
			if !bytes.Equal(existing, raw) {
				return fmt.Errorf("existing sidecar %s has different bytes", path)
			}
			return s.sync(dir)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	renamed = true
	return s.sync(dir)
}

func readRegularCapped(path string, limit int) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > int64(limit) {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	raw, readErr := io.ReadAll(io.LimitReader(f, int64(limit)+1))
	closeErr := f.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	if len(raw) > limit {
		return nil, fmt.Errorf("%s exceeds %d bytes", path, limit)
	}
	return raw, nil
}
