package content

import (
	"context"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
)

func writeTxFolderFile(t *testing.T, dir, txid string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, txid+".tx"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// countingBlockSource is fakeBlockSource counting its cache lookups and
// block fetches.
type countingBlockSource struct {
	fakeBlockSource
	lookups, fetches atomic.Int32
}

func (c *countingBlockSource) LookupCachedTx(txid string) (string, bool) {
	c.lookups.Add(1)
	return c.fakeBlockSource.LookupCachedTx(txid)
}

func (c *countingBlockSource) FetchTxFromBlock(txid, blockHash string) (string, error) {
	c.fetches.Add(1)
	return c.fakeBlockSource.FetchTxFromBlock(txid, blockHash)
}

// countingTxSource is fakeTxSource counting its fetches.
type countingTxSource struct {
	fakeTxSource
	calls atomic.Int32
}

func (c *countingTxSource) FetchRawTx(txid string) (string, error) {
	c.calls.Add(1)
	return c.fakeTxSource.FetchRawTx(txid)
}

// TestFetchRawTx_FolderServedBeforeBlockCache: the tx folder, the block
// cache, and P2P are all wired, and only the folder's bytes hash to the
// txid. The folder's bytes are returned, and the block cache and P2P are
// never asked: a lookup-counting block cache sees 0 lookups. (A result
// alone would not prove the order: with the folder tried after the block
// cache, the block cache's mismatched bytes would be refused and the
// folder's returned all the same.)
func TestFetchRawTx_FolderServedBeforeBlockCache(t *testing.T) {
	correctRaw := []byte{0x01, 0x02, 0x03, 0x04, 0x05}
	correctHex := hex.EncodeToString(correctRaw)
	txid := realTxid(correctRaw)
	wrongHex := hex.EncodeToString([]byte{0xff, 0xff, 0xff, 0xff})

	dir := t.TempDir()
	writeTxFolderFile(t, dir, txid, correctRaw)
	block := &countingBlockSource{fakeBlockSource: fakeBlockSource{cachedHex: wrongHex, cachedOK: true, blockHex: wrongHex}}
	p2p := &countingTxSource{fakeTxSource: fakeTxSource{rawHex: wrongHex}}

	s := NewServer("", p2p, block, nil)
	s.SetTxFolder(txsource.NewFolderSource(dir, 1_000_000, nil))

	got, err := s.fetchRawTx(context.Background(), txid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != correctHex {
		t.Fatalf("got %q, want %q (the folder's bytes, not the block cache's)", got, correctHex)
	}
	if n := block.lookups.Load(); n != 0 {
		t.Fatalf("block cache looked up %d time(s) for a txid the folder holds, want 0", n)
	}
	if block.fetches.Load() != 0 || p2p.calls.Load() != 0 {
		t.Fatalf("later sources asked: %d block fetch(es), %d P2P fetch(es); want 0", block.fetches.Load(), p2p.calls.Load())
	}
}

// TestFetchRawTx_FolderMismatchFallsThroughToBlockCache: a folder file
// under this txid's name but holding another tx's bytes must be treated
// as a miss, logged as a tx_folder mismatch, falling through to the next
// source (the block cache here, asked exactly once), never returned or
// cached.
func TestFetchRawTx_FolderMismatchFallsThroughToBlockCache(t *testing.T) {
	correctRaw := []byte{0xaa, 0xbb, 0xcc}
	correctHex := hex.EncodeToString(correctRaw)
	txid := realTxid(correctRaw)
	wrongRaw := []byte{0x00, 0x11, 0x22, 0x33}

	dir := t.TempDir()
	writeTxFolderFile(t, dir, txid, wrongRaw) // under txid's name, wrong bytes

	block := &countingBlockSource{fakeBlockSource: fakeBlockSource{cachedHex: correctHex, cachedOK: true}}
	s := NewServer("", nil, block, nil)
	s.SetTxFolder(txsource.NewFolderSource(dir, 1_000_000, nil))

	got, err := s.fetchRawTx(context.Background(), txid)
	if err != nil {
		t.Fatalf("expected fallthrough to the block cache, got error: %v", err)
	}
	if got != correctHex {
		t.Fatalf("got %q, want %q", got, correctHex)
	}
	if n := block.lookups.Load(); n != 1 {
		t.Fatalf("block cache looked up %d time(s), want 1 (after the folder's miss)", n)
	}
	s.txidMismatchLimiter.mu.Lock()
	_, logged := s.txidMismatchLimiter.last["tx_folder"]
	s.txidMismatchLimiter.mu.Unlock()
	if !logged {
		t.Fatal("the folder's mismatched file was not logged as a tx_folder mismatch")
	}
}

// TestFetchRawTx_ProvidersTriedWhenConfigured: with SetProviders wired,
// fetchRawTx must use the provider list (here: one stub acting as
// WhatsOnChain) in the same position the single-WhatsOnChain step used to
// occupy, rather than ever touching s.wocURL's own (unconfigured, would
// hit the real network) path.
func TestFetchRawTx_ProvidersTriedWhenConfigured(t *testing.T) {
	raw := []byte{0x07, 0x08, 0x09}
	rawHex := hex.EncodeToString(raw)
	txid := realTxid(raw)

	mux := http.NewServeMux()
	mux.HandleFunc("/tx/{txid}/hex", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(rawHex))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	providers, err := txsource.NewProviders([]string{txsource.WhatsOnChain}, txsource.URLOverrides{WhatsOnChain: srv.URL}, nil)
	if err != nil {
		t.Fatal(err)
	}

	s := NewServer("http://127.0.0.1:1", nil, nil, nil) // a wocURL that would fail fast if ever dialed
	s.SetProviders(providers)

	got, err := s.fetchRawTx(context.Background(), txid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != rawHex {
		t.Fatalf("got %q, want %q", got, rawHex)
	}
}

// TestFetchRawTx_NoProvidersConfiguredKeepsWoCOnlyPath confirms that
// without SetProviders, fetchRawTx's WhatsOnChain-only behavior (driven by
// NewServer's wocURL argument) is completely unchanged — the same
// stub-based assertion internal/content/serve_test.go's pre-existing tests
// make, repeated here to pin it specifically against a regression in the
// new dispatch added to fetchRawTxFromProviders.
func TestFetchRawTx_NoProvidersConfiguredKeepsWoCOnlyPath(t *testing.T) {
	bAddr := "19HxigV4QyBv3tHpQVcUEQyq1pzZVdoAut"
	script := buildBProtocolScript(bAddr, []byte("hi"), "text/plain")
	tx := buildTestTx([][]byte{script})
	txHex := hex.EncodeToString(tx)
	txid := realTxid(tx)

	s := newWoCStub(t, []byte(txHex), nil)
	got, err := s.fetchRawTx(context.Background(), txid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != txHex {
		t.Fatalf("got %q, want %q", got, txHex)
	}
}
