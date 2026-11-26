package content

import (
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/BSVanon/Anvil/internal/txsource"
)

func writeTxFolderFile(t *testing.T, dir, txid string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, txid+".tx"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// TestFetchRawTx_FolderServedBeforeBlockCache: the tx folder, the block
// cache, and P2P are all wired with DIFFERENT answers — only the folder's
// bytes genuinely hash to the txid, so a result matching them (rather than
// erroring, which is what would happen if the folder were skipped and the
// mismatched block-cache entry were tried and logged as the failure)
// proves the folder runs first.
func TestFetchRawTx_FolderServedBeforeBlockCache(t *testing.T) {
	correctRaw := []byte{0x01, 0x02, 0x03, 0x04, 0x05}
	correctHex := hex.EncodeToString(correctRaw)
	txid := realTxid(correctRaw)
	wrongHex := hex.EncodeToString([]byte{0xff, 0xff, 0xff, 0xff})

	dir := t.TempDir()
	writeTxFolderFile(t, dir, txid, correctRaw)
	block := &fakeBlockSource{cachedHex: wrongHex, cachedOK: true}
	p2p := &fakeTxSource{rawHex: wrongHex}

	s := NewServer("", p2p, block, nil)
	s.SetTxFolder(txsource.NewFolderSource(dir, 1_000_000, nil))

	got, err := s.fetchRawTx(txid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != correctHex {
		t.Fatalf("got %q, want %q (the folder's bytes, not the block cache's)", got, correctHex)
	}
}

// TestFetchRawTx_FolderMismatchFallsThroughToBlockCache: a folder file
// under this txid's name but holding another tx's bytes must be treated
// as a miss, falling through to the next source (the block cache here),
// never returned or cached.
func TestFetchRawTx_FolderMismatchFallsThroughToBlockCache(t *testing.T) {
	correctRaw := []byte{0xaa, 0xbb, 0xcc}
	correctHex := hex.EncodeToString(correctRaw)
	txid := realTxid(correctRaw)
	wrongRaw := []byte{0x00, 0x11, 0x22, 0x33}

	dir := t.TempDir()
	writeTxFolderFile(t, dir, txid, wrongRaw) // under txid's name, wrong bytes

	block := &fakeBlockSource{cachedHex: correctHex, cachedOK: true}
	s := NewServer("", nil, block, nil)
	s.SetTxFolder(txsource.NewFolderSource(dir, 1_000_000, nil))

	got, err := s.fetchRawTx(txid)
	if err != nil {
		t.Fatalf("expected fallthrough to the block cache, got error: %v", err)
	}
	if got != correctHex {
		t.Fatalf("got %q, want %q", got, correctHex)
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

	got, err := s.fetchRawTx(txid)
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
	got, err := s.fetchRawTx(txid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != txHex {
		t.Fatalf("got %q, want %q", got, txHex)
	}
}
