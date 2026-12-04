package ohttpgateway

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const (
	dirMode  os.FileMode = 0o700
	fileMode os.FileMode = 0o600
)

var syncDirectory = func(dir *os.File) error { return dir.Sync() }

func ensureDir(dir string) error {
	if err := os.MkdirAll(dir, dirMode); err != nil {
		return fmt.Errorf("ohttp: create key directory: %w", err)
	}
	if err := os.Chmod(dir, dirMode); err != nil {
		return fmt.Errorf("ohttp: protect key directory: %w", err)
	}
	return nil
}

func writeAtomic(path string, data []byte) (committed bool, err error) {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return false, fmt.Errorf("ohttp: create temporary key file: %w", err)
	}
	name := tmp.Name()
	defer func() {
		if err != nil {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	if err = tmp.Chmod(fileMode); err != nil {
		return false, fmt.Errorf("ohttp: protect temporary key file: %w", err)
	}
	if _, err = tmp.Write(data); err != nil {
		return false, fmt.Errorf("ohttp: write temporary key file: %w", err)
	}
	if err = tmp.Sync(); err != nil {
		return false, fmt.Errorf("ohttp: sync temporary key file: %w", err)
	}
	if err = tmp.Close(); err != nil {
		return false, fmt.Errorf("ohttp: close temporary key file: %w", err)
	}
	if err = os.Rename(name, path); err != nil {
		return false, fmt.Errorf("ohttp: replace key file: %w", err)
	}
	committed = true
	if err = os.Chmod(path, fileMode); err != nil {
		return true, fmt.Errorf("ohttp: protect key file: %w", err)
	}
	d, err := os.Open(dir)
	if err != nil {
		return true, fmt.Errorf("ohttp: open key directory: %w", err)
	}
	defer d.Close()
	if err = syncDirectory(d); err != nil && !errors.Is(err, os.ErrInvalid) {
		return true, fmt.Errorf("ohttp: sync key directory: %w", err)
	}
	return true, nil
}

func removeTemps(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasPrefix(entry.Name(), ".tmp-") {
			_ = os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}
