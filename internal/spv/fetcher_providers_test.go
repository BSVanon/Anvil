package spv

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefnorm/beefnormtest"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// realTxid mirrors internal/content and internal/txsource's own test
// helper of the same name and formula: the double-SHA256 of raw, in the
// usual display order.
func realTxid(raw []byte) string {
	return chainhash.DoubleHashH(raw).String()
}

// displayHex is the inverse of tscNodeToElement's own
// hex.DecodeString+reverseBytes: it turns an internal-order hash (as held
// in a *transaction.PathElement, exactly like txidHash built from
// chainhash.NewHashFromHex) back into the display-order hex string a TSC
// proof JSON reply carries. Reversal is its own inverse, so feeding this
// right back through tscNodeToElement reconstructs h exactly.
func displayHex(h *chainhash.Hash) string {
	b := append([]byte{}, h[:]...)
	for i, j := 0, len(b)-1; i < j; i, j = i+1, j-1 {
		b[i], b[j] = b[j], b[i]
	}
	return fmt.Sprintf("%x", b)
}

// level0Sibling returns the one PathElement at level 0 of a single-tx
// beefnormtest proof that is NOT the txid leaf itself — the sibling hash a
// TSC proof's nodes[0] would carry.
func level0Sibling(mp *transaction.MerklePath) *transaction.PathElement {
	for _, el := range mp.Path[0] {
		if el.Txid == nil || !*el.Txid {
			return el
		}
	}
	return nil
}

// TestFetchBEEF_SucceedsViaBananaBlocksWhenWhatsOnChainFails: ARC supplies
// the block height (as it already can today) but no merkle path;
// WhatsOnChain is unreachable for everything it would otherwise be asked
// (the provider list's own WhatsOnChain client); BananaBlocks answers the
// proof. The raw tx comes from the local folder (Part 1 of this brick) so
// this test exercises exactly one thing — the provider proof fallback —
// without also racing BananaBlocks' own request pacing against itself (a
// real client would not call the same provider for both raw tx and proof
// within its pacing gap over a real, slow network; a local httptest server
// answers fast enough that it would, which TestGate_PacesSteadyState in
// internal/txsource already covers on its own). FetchBEEF must still
// succeed, sourced from BananaBlocks, and the BEEF it builds must actually
// verify against the block the proof really describes — proving
// fetchHeightAndProof's provider fallback produces a usable, correct
// result, not just "no error".
func TestFetchBEEF_SucceedsViaBananaBlocksWhenWhatsOnChainFails(t *testing.T) {
	subject := beefnormtest.Parent(9001, 1, 1000)
	txidHash := subject.TxID()
	txidHex := txidHash.String()
	rawRaw := subject.Bytes()

	const height = uint32(900700)
	blk := beefnormtest.NewBlock(height, 1, []*chainhash.Hash{txidHash}, []uint64{0})
	sib := level0Sibling(blk.Proof(0))
	if sib == nil {
		t.Fatal("test setup: expected a level-0 sibling")
	}
	nodeHex := displayHex(sib.Hash)

	arcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"txid":"%s","txStatus":"MINED","blockHeight":%d}`, txidHex, height)
	}))
	t.Cleanup(arcSrv.Close)

	wocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(wocSrv.Close)

	bbSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/proof"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"index":0,"txOrId":"%s","targetType":"merkleRoot","target":"irrelevant-here","nodes":["%s"]}`, txidHex, nodeHex)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(bbSrv.Close)

	providers, err := txsource.NewProviders(
		[]string{txsource.WhatsOnChain, txsource.BananaBlocks},
		txsource.URLOverrides{WhatsOnChain: wocSrv.URL, BananaBlocks: bbSrv.URL},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, txidHex+".tx"), rawRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	f := NewProofFetcher(txrelay.NewARCClient(arcSrv.URL, ""), slog.Default())
	f.SetBaseURL(wocSrv.URL) // the plain (non-provider-list) WoC height lookup also fails
	f.SetProviders(providers)
	f.SetTxFolder(txsource.NewFolderSource(dir, 1_000_000, nil))

	beefBytes, source, err := f.FetchBEEF(txidHex)
	if err != nil {
		t.Fatalf("FetchBEEF: unexpected error: %v", err)
	}
	if source != txsource.BananaBlocks {
		t.Fatalf("got source %q, want %q", source, txsource.BananaBlocks)
	}

	res, err := NewValidator(beefnormtest.Tracker{}.Add(blk)).ValidateBEEF(context.Background(), beefBytes)
	if err != nil {
		t.Fatalf("validator error: %v", err)
	}
	if !res.Valid || res.Confidence != ConfidenceSPVVerified {
		t.Fatalf("expected the BananaBlocks-sourced BEEF to verify, got %+v", res)
	}
}

// TestFetchBEEF_ProviderProofForWrongBlockFailsVerification: ARC supplies a
// confirmed height for subject, but the configured provider's "proof" is
// really the real block's proof for a DIFFERENT transaction (the decoy) —
// well-formed, but not actually placing subject anywhere in that block.
// FetchBEEF itself does not verify anything, so it still builds a BEEF; the
// existing SPV verification path (internal/spv.Validator, the same one
// internal/api's fetchedBEEFVerified / fetchedBEEFSPVVerified call before
// ever caching or serving a fetched BEEF) must reject it.
func TestFetchBEEF_ProviderProofForWrongBlockFailsVerification(t *testing.T) {
	subject := beefnormtest.Parent(9002, 1, 1000)
	subjectHex := subject.TxID().String()
	rawRaw := subject.Bytes()

	decoy := beefnormtest.Parent(9003, 1, 1000)
	const height = uint32(900800)
	blk := beefnormtest.NewBlock(height, 1, []*chainhash.Hash{decoy.TxID()}, []uint64{0})
	sib := level0Sibling(blk.Proof(0))
	if sib == nil {
		t.Fatal("test setup: expected a level-0 sibling")
	}
	badNodeHex := displayHex(sib.Hash)

	arcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"txid":"%s","txStatus":"MINED","blockHeight":%d}`, subjectHex, height)
	}))
	t.Cleanup(arcSrv.Close)

	// A single WhatsOnChain-only provider list, answering with the decoy's
	// real (but, for subject, meaningless) proof data under subject's own
	// txid — the provider's sanity check in providers_http.go only
	// confirms the claimed txOrId matches what was asked; it cannot know
	// whether the index/nodes actually combine to any real block's root.
	// The raw tx comes from the local folder, so this provider is only
	// ever asked for the proof — see the pacing-collision note on the
	// success test above.
	provSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/proof/tsc"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `[{"index":0,"txOrId":"%s","target":"irrelevant-here","nodes":["%s"]}]`, subjectHex, badNodeHex)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(provSrv.Close)

	providers, err := txsource.NewProviders(
		[]string{txsource.WhatsOnChain},
		txsource.URLOverrides{WhatsOnChain: provSrv.URL},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, subjectHex+".tx"), rawRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	f := NewProofFetcher(txrelay.NewARCClient(arcSrv.URL, ""), slog.Default())
	f.SetProviders(providers)
	f.SetTxFolder(txsource.NewFolderSource(dir, 1_000_000, nil))

	beefBytes, source, err := f.FetchBEEF(subjectHex)
	if err != nil {
		t.Fatalf("FetchBEEF itself does not verify anything — it should still build a (bogus) BEEF: %v", err)
	}
	if source != txsource.WhatsOnChain {
		t.Fatalf("got source %q, want %q", source, txsource.WhatsOnChain)
	}

	res, err := NewValidator(beefnormtest.Tracker{}.Add(blk)).ValidateBEEF(context.Background(), beefBytes)
	if err != nil {
		t.Fatalf("validator error: %v", err)
	}
	if res.Valid || res.Confidence != ConfidenceInvalid {
		t.Fatalf("a proof that does not place subject in block %d must fail verification and never be served, got %+v", height, res)
	}
}

// TestTxStatusNeverCallsConfiguredProviders pins that TxStatus — an
// unverified status probe payment flows rely on — never reaches a
// configured provider, even when ARC is unavailable and it falls back to
// WhatsOnChain. Every configured provider endpoint fails the test outright
// if hit.
func TestTxStatusNeverCallsConfiguredProviders(t *testing.T) {
	wocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"blockheight":900900}`)
	}))
	t.Cleanup(wocSrv.Close)

	providerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("TxStatus must never call a configured provider, got a request for %s", r.URL.Path)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(providerSrv.Close)

	providers, err := txsource.NewProviders(txsource.DefaultOrder, txsource.URLOverrides{
		WhatsOnChain: providerSrv.URL,
		BananaBlocks: providerSrv.URL,
		Bitails:      providerSrv.URL,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}

	f := NewProofFetcher(nil, slog.Default())
	f.SetBaseURL(wocSrv.URL)
	f.SetProviders(providers)

	st, err := f.TxStatus(statusTestTxID)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !st.Found || !st.Mined || st.BlockHeight != 900900 {
		t.Fatalf("got %+v, want Found+Mined+BlockHeight=900900 from WoC, untouched by the configured providers", st)
	}
}

// TestFetchRawTx_FolderServedBeforeWhatsOnChain: with a local tx folder
// wired, spv's fetchRawTx must serve the folder's bytes without ever
// reaching WhatsOnChain — mirroring internal/content's
// TestFetchRawTx_FolderServedBeforeBlockCache for this package's own raw-tx
// dispatcher.
func TestFetchRawTx_FolderServedBeforeWhatsOnChain(t *testing.T) {
	correctRaw := []byte{0x01, 0x02, 0x03, 0x04, 0x05}
	correctHex := fmt.Sprintf("%x", correctRaw)
	txid := realTxid(correctRaw)

	wocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("WhatsOnChain must not be reached when the local tx folder already answered")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(wocSrv.Close)

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, txid+".tx"), correctRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	f := NewProofFetcher(nil, slog.Default())
	f.SetBaseURL(wocSrv.URL)
	f.SetTxFolder(txsource.NewFolderSource(dir, 1_000_000, nil))

	got, err := f.fetchRawTx(txid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != correctHex {
		t.Fatalf("got %q, want %q", got, correctHex)
	}
}
