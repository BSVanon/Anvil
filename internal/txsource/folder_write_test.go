package txsource

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newTestWriter(dir string, max int64) *FolderWriter {
	w := NewFolderWriter(dir, max, 0)
	w.freeBytes = func(string) (uint64, error) { return 1 << 40, nil }
	return w
}

func TestFolderWriterPutRepliesAndRepairs(t *testing.T) {
	dir := t.TempDir()
	raw := writerTestTx(1)
	txid := realTxid(raw)
	w := newTestWriter(dir, 1024)

	for _, want := range []ResultStatus{StatusWritten, StatusExists} {
		got, err := w.Put(txid, raw)
		if err != nil || got.Status != want {
			t.Fatalf("Put = %#v, %v; want %q", got, err, want)
		}
	}
	writeTxFile(t, dir, txid, []byte("corrupt"))
	got, err := w.Put(txid, raw)
	if err != nil || got.Status != StatusRepaired {
		t.Fatalf("repair Put = %#v, %v; want repaired", got, err)
	}
	served, err := NewFolderSource(dir, 1024, nil).FetchRawTx(txid)
	if err != nil || string(served) != string(raw) {
		t.Fatalf("repaired file = %q, %v", served, err)
	}
	info, err := os.Stat(filepath.Join(dir, txid+".tx"))
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("transaction file mode = %v, %v; want 0644", info.Mode(), err)
	}
}

func TestFolderWriterRefusalsLeaveNoFileOrTemp(t *testing.T) {
	dir := t.TempDir()
	w := newTestWriter(dir, 100)
	tooBig := []byte("four")
	wrongID := realTxid(writerTestTx(2))
	for _, item := range []PutItem{{TxID: wrongID, Raw: writerTestTx(3)}} {
		got, err := w.Put(item.TxID, item.Raw)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != StatusMismatch {
			t.Fatalf("refusal status = %q, want %q", got.Status, StatusMismatch)
		}
	}
	w = newTestWriter(dir, 3)
	got, err := w.Put(realTxid(tooBig), tooBig)
	if err != nil || got.Status != StatusTooLarge {
		t.Fatalf("oversize refusal = %#v, %v", got, err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("refusal left entries: %v", entries)
	}
}

func TestFolderWriterBatchSyncsOnce(t *testing.T) {
	dir := t.TempDir()
	w := newTestWriter(dir, 1024)
	corrupt := writerTestTx(4)
	corruptID := realTxid(corrupt)
	writeTxFile(t, dir, corruptID, []byte("wrong"))
	first := writerTestTx(5)
	wrongID := realTxid(writerTestTx(6))
	var syncs int
	w.syncDir = func(string) error { syncs++; return nil }

	got, err := w.PutBatch([]PutItem{
		{TxID: realTxid(first), Raw: first},
		{TxID: wrongID, Raw: writerTestTx(7)},
		{TxID: "invalid", Raw: first},
		{TxID: corruptID, Raw: corrupt},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []ResultStatus{StatusWritten, StatusMismatch, StatusInvalid, StatusRepaired}
	for i := range want {
		if got[i].Status != want[i] {
			t.Fatalf("result %d = %q, want %q", i, got[i].Status, want[i])
		}
	}
	if syncs != 1 {
		t.Fatalf("directory syncs = %d, want one", syncs)
	}
}

func TestFolderWriterBatchStatusesAndLimits(t *testing.T) {
	dir := t.TempDir()
	w := newTestWriter(dir, 16)
	w.minFree = 1
	written := writerTestTx(8)
	repaired := writerTestTx(9)
	noSpace := writerTestTx(10)
	writeTxFile(t, dir, realTxid(repaired), []byte("corrupt"))
	freeChecks := 0
	w.freeBytes = func(string) (uint64, error) {
		freeChecks++
		if freeChecks == 3 {
			return 0, nil
		}
		return 1 << 40, nil
	}
	w.syncDir = func(string) error { return nil }
	got, err := w.PutBatch([]PutItem{
		{TxID: realTxid(written), Raw: written},
		{TxID: realTxid(written), Raw: written},
		{TxID: realTxid(repaired), Raw: repaired},
		{TxID: "invalid", Raw: written},
		{TxID: realTxid(writerTestTx(11)), Raw: writerTestTx(12)},
		{TxID: realTxid([]byte("oversize")), Raw: []byte("oversize transaction body")},
		{TxID: realTxid(noSpace), Raw: noSpace},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []ResultStatus{
		StatusWritten, StatusExists, StatusRepaired, StatusInvalid,
		StatusMismatch, StatusTooLarge, StatusNoSpace,
	}
	if len(got) != len(want) {
		t.Fatalf("results = %#v, want %d results", got, len(want))
	}
	for i, status := range want {
		if got[i].Status != status {
			t.Fatalf("result %d status = %q, want %q", i, got[i].Status, status)
		}
	}
	if _, err := w.PutBatch(make([]PutItem, BatchMaxItems+1), nil); !errors.Is(err, ErrBatchTooLarge) {
		t.Fatalf("item cap error = %v, want %v", err, ErrBatchTooLarge)
	}
	if _, err := w.PutBatch([]PutItem{{Raw: make([]byte, BatchMaxBytes+1)}}, nil); !errors.Is(err, ErrBatchTooLarge) {
		t.Fatalf("byte cap error = %v, want %v", err, ErrBatchTooLarge)
	}
}

func TestFolderWriterSyncsPartialBatchAndChecksExistingBeforeSpace(t *testing.T) {
	t.Run("partial batch", func(t *testing.T) {
		w := newTestWriter(t.TempDir(), 1024)
		first, second := writerTestTx(13), writerTestTx(14)
		checks, syncs := 0, 0
		w.freeBytes = func(string) (uint64, error) {
			checks++
			if checks == 2 {
				return 0, errors.New("statfs failed")
			}
			return 1 << 40, nil
		}
		w.syncDir = func(string) error { syncs++; return nil }
		got, err := w.PutBatch([]PutItem{
			{TxID: realTxid(first), Raw: first},
			{TxID: realTxid(second), Raw: second},
		}, nil)
		if err == nil {
			t.Fatal("PutBatch succeeded after free-space error")
		}
		if len(got) != 1 || got[0].Status != StatusWritten {
			t.Fatalf("processed results = %#v", got)
		}
		if syncs != 1 {
			t.Fatalf("directory syncs = %d, want one", syncs)
		}
	})
	t.Run("existing before space", func(t *testing.T) {
		w := newTestWriter(t.TempDir(), 1024)
		raw := writerTestTx(15)
		if got, err := w.Put(realTxid(raw), raw); err != nil || got.Status != StatusWritten {
			t.Fatalf("initial Put = %#v, %v", got, err)
		}
		w.freeBytes = func(string) (uint64, error) { return 0, nil }
		w.minFree = 1
		got, err := w.Put(realTxid(raw), raw)
		if err != nil || got.Status != StatusExists {
			t.Fatalf("full-disk repeat = %#v, %v; want exists", got, err)
		}
	})
}

func TestFolderWriterRefusesNonRegularTarget(t *testing.T) {
	dir := t.TempDir()
	raw := writerTestTx(16)
	txid := realTxid(raw)
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("unchanged"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, txid+".tx")); err != nil {
		t.Fatal(err)
	}
	if _, err := newTestWriter(dir, 1024).Put(txid, raw); err == nil {
		t.Fatal("Put accepted a symlink target")
	}
	got, err := os.ReadFile(outside)
	if err != nil || string(got) != "unchanged" {
		t.Fatalf("outside target = %q, %v", got, err)
	}
}

func TestFolderWriterLowSpaceAndInterruptedTemp(t *testing.T) {
	t.Run("low space", func(t *testing.T) {
		w := NewFolderWriter(t.TempDir(), 1024, 10)
		w.freeBytes = func(string) (uint64, error) { return 9, nil }
		raw := writerTestTx(17)
		got, err := w.Put(realTxid(raw), raw)
		if err != nil || got.Status != StatusNoSpace {
			t.Fatalf("Put = %#v, %v; want no_space", got, err)
		}
		if entries, err := os.ReadDir(w.dir); err != nil || len(entries) != 0 {
			t.Fatalf("low-space entries = %v, %v", entries, err)
		}
	})
	t.Run("interrupted before rename", func(t *testing.T) {
		dir := t.TempDir()
		raw := writerTestTx(18)
		txid := realTxid(raw)
		w := newTestWriter(dir, 1024)
		interrupted := errors.New("interrupted")
		w.afterTempWrite = func() error { return interrupted }
		if _, err := w.Put(txid, raw); !errors.Is(err, interrupted) {
			t.Fatalf("Put error = %v, want interruption", err)
		}
		if _, err := NewFolderSource(dir, 1024, nil).FetchRawTx(txid); !errors.Is(err, ErrMiss) {
			t.Fatalf("reader saw interrupted write: %v", err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), ".txfolder-") {
			t.Fatalf("temporary entries = %v, %v", entries, err)
		}
		listed, err := w.List("", 0)
		if err != nil || len(listed) != 0 {
			t.Fatalf("List = %#v, %v; temp must be ignored", listed, err)
		}
	})
}

func TestFolderWriterCheckListBoundaryAndOwner(t *testing.T) {
	dir := t.TempDir()
	w := newTestWriter(dir, 1024)
	raw := writerTestTx(19)
	txid := realTxid(raw)
	if _, err := w.Put(txid, raw); err != nil {
		t.Fatal(err)
	}
	checked, err := w.Check(txid)
	if err != nil || !checked.Exists || !checked.Verified || checked.Size != int64(len(raw)) {
		t.Fatalf("Check = %#v, %v", checked, err)
	}
	if _, err := w.Check("not-a-txid"); !errors.Is(err, ErrInvalidTxID) {
		t.Fatalf("invalid Check error = %v", err)
	}
	listed, err := w.List("", 1)
	if err != nil || len(listed) != 1 || listed[0].TxID != txid || !listed[0].Verified {
		t.Fatalf("List = %#v, %v", listed, err)
	}
	if _, err := w.List("", BatchMaxItems+1); err == nil {
		t.Fatal("over-limit List succeeded")
	}

}

func TestFolderWriterDataDirBoundary(t *testing.T) {
	dataDir := t.TempDir()
	folder := filepath.Join(dataDir, "transactions")
	if err := EnsureFolder(folder, dataDir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(folder); err != nil || !info.IsDir() {
		t.Fatalf("EnsureFolder = %v, %v", info, err)
	}
	err := CheckFolderWithinDataDir(filepath.Join(t.TempDir(), "outside"), dataDir)
	if !errors.Is(err, ErrFolderOutsideDataDir) || strings.Contains(err.Error(), "outside") {
		t.Fatalf("outside error = %v", err)
	}
	escape := t.TempDir()
	link := filepath.Join(dataDir, "link")
	if err := os.Symlink(escape, link); err != nil {
		t.Fatal(err)
	}
	if err := EnsureFolder(filepath.Join(link, "transactions"), dataDir); !errors.Is(err, ErrFolderOutsideDataDir) {
		t.Fatalf("symlink escape error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(escape, "transactions")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("symlink escape created outside folder: %v", err)
	}
	if _, err := os.Stat(filepath.Join(folder, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("unexpected write while checking boundary: %v", err)
	}
}
