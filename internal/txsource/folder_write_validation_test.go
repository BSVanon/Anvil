package txsource

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFolderWriterRejectsNonTransactionBlob(t *testing.T) {
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{name: "parse error", raw: []byte("not a transaction")},
		{name: "trailing bytes", raw: append(writerTestTx(21), 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			got, err := newTestWriter(dir, 1024).Put(TxID(tc.raw), tc.raw)
			if err != nil || got.Status != StatusInvalid {
				t.Fatalf("blob Put = %#v, %v; want invalid", got, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatalf("invalid blob left entries = %v, %v", entries, err)
			}
		})
	}
}

func TestFolderWriterDoesNotFollowTargetSwappedToSymlink(t *testing.T) {
	dir := t.TempDir()
	raw := writerTestTx(20)
	txid := TxID(raw)
	target := filepath.Join(dir, txid+".tx")
	if err := os.WriteFile(target, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	w := newTestWriter(dir, 1024)
	w.beforeExistingOpen = func() error {
		if err := os.Remove(target); err != nil {
			return err
		}
		return os.Symlink(outside, target)
	}
	if _, err := w.Put(txid, raw); err == nil || !strings.Contains(err.Error(), "without following links") {
		t.Fatalf("swapped target error = %v; want no-follow refusal", err)
	}
	got, err := os.ReadFile(outside)
	if err != nil || string(got) != string(raw) {
		t.Fatalf("outside target = %x, %v; want unchanged", got, err)
	}
}
