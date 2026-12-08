package spv

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/logquiet"
	"github.com/BSVanon/Anvil/internal/txsource"
)

// TestFetchRawTx_FolderMismatchIsQuietForAQuietCaller: for a log-quiet
// caller (internal/logquiet) a folder file that does not hash to its txid
// is no warning, and spends no warning slot: the next unmarked caller's
// mismatch is warned.
func TestFetchRawTx_FolderMismatchIsQuietForAQuietCaller(t *testing.T) {
	txid := strings.Repeat("c3", 32)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, txid+".tx"), []byte{0x01, 0x02, 0x03}, 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	f := NewProofFetcher(nil, slog.New(slog.NewTextHandler(&logs, nil)))
	f.SetBaseURL(statusServer(t, http.StatusNotFound, 0).URL)
	f.SetTxFolder(txsource.NewFolderSource(dir, 1_000_000, nil))
	warnings := func() int { return strings.Count(logs.String(), "local tx folder bytes did not hash") }

	if _, err := f.fetchRawTx(logquiet.With(context.Background()), txid); err == nil {
		t.Fatal("fetchRawTx served a folder file that does not hash to its txid")
	}
	if warnings() != 0 {
		t.Fatalf("a quiet caller's mismatch was logged at info or above:\n%s", logs.String())
	}
	_, _ = f.fetchRawTx(context.Background(), txid)
	if warnings() != 1 {
		t.Fatalf("%d warnings for the unmarked caller, want 1", warnings())
	}
}
