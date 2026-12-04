package mempool

import (
	"log/slog"
	"testing"
)

func TestWatcherRejectsChecksumInvalidAddress(t *testing.T) {
	w := NewWatcher(nil, slog.Default())
	if err := w.Add("1B1zP1eP5QGefi2DMPTfTL5SLmv7DivfNa"); err == nil {
		t.Fatal("accepted checksum-invalid address")
	}
}
