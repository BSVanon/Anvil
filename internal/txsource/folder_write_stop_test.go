package txsource

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestFolderWriterStopBetweenItemsSyncsProcessedChanges(t *testing.T) {
	dir := t.TempDir()
	w := newTestWriter(dir, 1024)
	first, second := writerTestTx(31), writerTestTx(32)
	syncs := 0
	w.syncDir = func(string) error {
		syncs++
		return nil
	}
	checks := 0
	results, err := w.PutBatch([]PutItem{
		{TxID: realTxid(first), Raw: first},
		{TxID: realTxid(second), Raw: second},
	}, func() bool {
		checks++
		return true
	})
	if !errors.Is(err, ErrBatchStopped) {
		t.Fatalf("PutBatch error = %v, want stopped", err)
	}
	if len(results) != 1 || results[0].Status != StatusWritten {
		t.Fatalf("processed results = %#v, want first item only", results)
	}
	if checks != 1 || syncs != 1 {
		t.Fatalf("stop checks = %d, directory syncs = %d; want one each", checks, syncs)
	}
	if _, err := os.Stat(filepath.Join(dir, realTxid(second)+".tx")); !os.IsNotExist(err) {
		t.Fatalf("second item was written after stop: %v", err)
	}
}
