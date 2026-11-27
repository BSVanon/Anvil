package txsource

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestFolderSourceRefusesFIFOWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	txid := realTxid([]byte("fifo"))
	path := filepath.Join(dir, txid+".tx")
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	s := NewFolderSource(dir, 1024, nil)
	done := make(chan error, 1)
	go func() {
		_, err := s.FetchRawTx(txid)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrMiss) || !strings.Contains(err.Error(), "not a regular file") {
			t.Fatalf("FIFO error = %v, want a non-regular-file miss", err)
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatal("FetchRawTx blocked opening a FIFO")
	}
}

func TestFolderSourceRefusesSymlinkToDeviceWithoutReading(t *testing.T) {
	if _, err := os.Stat("/dev/zero"); err != nil {
		t.Skip("/dev/zero is unavailable")
	}
	dir := t.TempDir()
	txid := realTxid([]byte("device"))
	if err := os.Symlink("/dev/zero", filepath.Join(dir, txid+".tx")); err != nil {
		t.Fatal(err)
	}
	_, err := NewFolderSource(dir, 1<<20, nil).FetchRawTx(txid)
	if !errors.Is(err, ErrMiss) || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("device symlink error = %v, want refusal before a read", err)
	}
}
