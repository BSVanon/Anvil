package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

var errTestByteCap = errors.New("byte cap exceeded")

type testCappedStore struct {
	dir       string
	used, cap int
}

func (s *testCappedStore) write(name, data string, oldSize int, before func(WriteStep) error) error {
	newSize := len(data)
	if s.used-oldSize+newSize > s.cap {
		return errTestByteCap
	}
	err := WriteFileAtomic(filepath.Join(s.dir, name), []byte(data), WriteOptions{
		Perm: 0600, UID: -1, GID: -1, Before: before,
	})
	switch Classify(err) {
	case Committed:
		s.used += newSize - oldSize
	case Uncertain:
		s.used += max(oldSize, newSize) - oldSize
	}
	return err
}

func TestUncertainWriteAccounting(t *testing.T) {
	store := testCappedStore{dir: t.TempDir(), cap: 8}
	if err := store.write("record", "old", 0, nil); err != nil {
		t.Fatal(err)
	}
	err := store.write("record", "longer", len("old"), failStep(WriteDirSync, errPersistenceStep))
	if Classify(err) != Uncertain || store.used != len("longer") {
		t.Fatalf("update error = %v (%v), byte charge = %d, want Uncertain and 6 bytes", err, Classify(err), store.used)
	}
	if err := store.write("other", "new", 0, nil); !errors.Is(err, errTestByteCap) {
		t.Fatalf("write over cap: %v", err)
	}

	restarted := testCappedStore{dir: store.dir, cap: store.cap}
	entries, err := os.ReadDir(restarted.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatal(err)
		}
		restarted.used += int(info.Size())
	}
	if restarted.used != len("longer") {
		t.Fatalf("byte charge after reload = %d, want %d", restarted.used, len("longer"))
	}
	if err := restarted.write("other", "ok", 0, nil); err != nil {
		t.Fatalf("write within cap after reload: %v", err)
	}

	t.Run("shrink", func(t *testing.T) {
		store := testCappedStore{dir: t.TempDir(), cap: 8}
		if err := store.write("record", "longer", 0, nil); err != nil {
			t.Fatal(err)
		}
		err := store.write("record", "new", len("longer"), failStep(WriteDirSync, errPersistenceStep))
		if Classify(err) != Uncertain || store.used != len("longer") {
			t.Errorf("shrink error = %v (%v), byte charge = %d, want Uncertain and 6 bytes", err, Classify(err), store.used)
		}
		if err := store.write("other", "new", 0, nil); !errors.Is(err, errTestByteCap) {
			t.Errorf("write after uncertain shrink: %v, want byte cap error", err)
		}
	})
}
