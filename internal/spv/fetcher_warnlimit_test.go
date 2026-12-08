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
	"time"

	"github.com/BSVanon/Anvil/internal/txsource"
)

// TestFetchRawTx_FolderMismatchWarningIsRateLimited: a folder file that
// does not hash to its txid is logged once per txid per interval, with
// source tx_folder, however often that txid is asked for.
func TestFetchRawTx_FolderMismatchWarningIsRateLimited(t *testing.T) {
	txA, txB := strings.Repeat("a1", 32), strings.Repeat("b2", 32)
	dir := t.TempDir()
	for _, txid := range []string{txA, txB} {
		if err := os.WriteFile(filepath.Join(dir, txid+".tx"), []byte{0x01, 0x02, 0x03}, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var logs bytes.Buffer
	f := NewProofFetcher(nil, slog.New(slog.NewTextHandler(&logs, nil)))
	f.SetBaseURL(statusServer(t, http.StatusNotFound, 0).URL)
	f.SetTxFolder(txsource.NewFolderSource(dir, 1_000_000, nil))
	now := time.Unix(1_800_000_000, 0)
	f.folderWarn.now = func() time.Time { return now }

	warnings := func() int { return strings.Count(logs.String(), "local tx folder bytes did not hash") }
	for i := 0; i < 50; i++ {
		if _, err := f.fetchRawTx(context.Background(), txA); err == nil {
			t.Fatal("fetchRawTx served a folder file that does not hash to its txid")
		}
	}
	if got := warnings(); got != 1 {
		t.Fatalf("50 requests for one mismatched txid logged %d warnings, want 1", got)
	}
	if !strings.Contains(logs.String(), "source=tx_folder") {
		t.Fatalf("warning does not name source tx_folder: %s", logs.String())
	}

	_, _ = f.fetchRawTx(context.Background(), txB)
	if got := warnings(); got != 2 {
		t.Fatalf("a second mismatched txid gave %d warnings in all, want its own (2)", got)
	}

	now = now.Add(folderWarnInterval)
	_, _ = f.fetchRawTx(context.Background(), txA)
	if got := warnings(); got != 3 {
		t.Fatalf("after the interval the first txid gave %d warnings in all, want one more (3)", got)
	}
}

// TestWarnLimiter_BoundsKeys: once maxKeys txids were all logged within the
// interval, a new one is refused until one ages out; a nil limiter allows
// everything.
func TestWarnLimiter_BoundsKeys(t *testing.T) {
	var nilLimiter *warnLimiter
	if !nilLimiter.allow("x") {
		t.Fatal("a nil limiter refused")
	}
	l := newWarnLimiter(time.Minute, 2)
	now := time.Unix(1_800_000_000, 0)
	l.now = func() time.Time { return now }
	if !l.allow("a") || !l.allow("b") {
		t.Fatal("refused a key below the bound")
	}
	if l.allow("a") {
		t.Fatal("allowed a repeat inside the interval")
	}
	if l.allow("c") {
		t.Fatal("allowed a new key with the map full of fresh entries")
	}
	now = now.Add(time.Minute)
	if !l.allow("c") {
		t.Fatal("refused a new key after the old ones aged out")
	}
	if len(l.last) > 2 {
		t.Fatalf("limiter holds %d keys, bound is 2", len(l.last))
	}
}
