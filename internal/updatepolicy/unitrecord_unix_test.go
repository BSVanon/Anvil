//go:build linux || darwin

package updatepolicy

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestUnitRecordRoundTripIsRootOwnedSingleLink(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: root, UID: os.Geteuid()}
	if _, err := scope.ReadUnitRecord(dataDir, os.Geteuid()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing record err=%v", err)
	}
	unit := filepath.Join(root, "anvil-a.service")
	mustWriteMode(t, unit, []byte("[Service]\n"), 0644)
	fingerprint, err := StatUnitFile(unit)
	if err != nil || fingerprint.Path != unit || fingerprint.Size != int64(len("[Service]\n")) || fingerprint.Inode == 0 {
		t.Fatalf("fingerprint=%+v err=%v", fingerprint, err)
	}
	record := validUnitRecord()
	record.Files = []UnitFileFingerprint{fingerprint}
	if err := scope.WriteUnitRecord(dataDir, os.Geteuid(), record); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(filepath.Join(dataDir, UnitRecordFileName))
	if err != nil || info.Mode() != 0644 {
		t.Fatalf("record mode=%v err=%v", info.Mode(), err)
	}
	got, err := scope.ReadUnitRecord(dataDir, os.Geteuid())
	if err != nil || got.Files[0] != fingerprint || got.Service != record.Service {
		t.Fatalf("record=%+v err=%v", got, err)
	}
	// A second link to the record is refused.
	if err := os.Link(filepath.Join(dataDir, UnitRecordFileName), filepath.Join(root, "second")); err != nil {
		t.Fatal(err)
	}
	if _, err := scope.ReadUnitRecord(dataDir, os.Geteuid()); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("linked record err=%v", err)
	}
	// An invalid record is never written.
	record.Outcome = "maybe"
	if err := scope.WriteUnitRecord(dataDir, os.Geteuid(), record); err == nil {
		t.Fatal("invalid record written")
	}
}

// A busy record writer never removes a name it did not create.
func TestReviewBusyRecordWriteDoesNotDeleteCurrentEntry(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	if err := os.Mkdir(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dataDir, 0755); err != nil {
		t.Fatal(err)
	}
	scope := RootScope{Path: root, UID: os.Geteuid()}
	if err := scope.WriteUnitRecord(dataDir, os.Geteuid(), validUnitRecord()); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err := lockDataDirUntil(dir, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	defer unlockDataDir(dir)
	recordPath := filepath.Join(dataDir, UnitRecordFileName)
	if err := os.Rename(recordPath, filepath.Join(dataDir, "earlier-record")); err != nil {
		t.Fatal(err)
	}
	const replacement = "replacement"
	if err := os.WriteFile(recordPath, []byte(replacement), 0600); err != nil {
		t.Fatal(err)
	}
	if err := scope.WriteUnitRecord(dataDir, os.Geteuid(), validUnitRecord()); err == nil {
		t.Fatal("write succeeded behind a held lock")
	}
	if raw, err := os.ReadFile(recordPath); err != nil || string(raw) != replacement {
		t.Fatalf("replacement=%q err=%v", raw, err)
	}
}
