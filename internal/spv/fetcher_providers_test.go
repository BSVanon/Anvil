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
	"sync/atomic"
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
// proof, with its merkle-root target, so its height can only be ARC's. The
// raw tx comes from the local folder so this test exercises exactly one
// thing, the provider proof fallback, without also racing BananaBlocks' own
// request pacing against itself. The proof checks out against this node's
// headers (the root at ARC's height), so FetchBEEF must succeed, sourced
// from BananaBlocks, and the BEEF it builds must verify against the block
// the proof really describes. TestFetchBEEF_DefaultOrderBananaBlocksRoot-
// ThenBitails (fetcher_proofcheck_test.go) covers the case with no height
// from ARC or WhatsOnChain at all.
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
	f.SetHeaderLookup(newTestHeaders().withBlock(t, blk, ""))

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
// really the real block's proof for a DIFFERENT transaction (the decoy):
// well-formed, but not placing subject anywhere in that block. FetchBEEF now
// checks each provider proof's root against this node's headers before
// using it, so it must refuse this one, saying no provider proof checked
// out (never "unconfirmed"), and build no BEEF. The consumers' own SPV
// verification (internal/spv.Validator, as internal/api's
// fetchedBEEFVerified / fetchedBEEFSPVVerified call it before caching or
// serving a fetched BEEF) still runs on whatever FetchBEEF does return, and
// still rejects a BEEF built from this proof on its own.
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
	// txid. The provider's sanity check in providers_http.go only confirms
	// the claimed txOrId matches what was asked; it cannot know whether the
	// index/nodes combine to any real block's root. The raw tx comes from
	// the local folder, so this provider is only ever asked for the proof.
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
	f.SetHeaderLookup(newTestHeaders().withBlock(t, blk, ""))

	beefBytes, _, err := f.FetchBEEF(subjectHex)
	if err == nil {
		t.Fatalf("FetchBEEF used a provider proof whose root is not this node's header root (%d bytes)", len(beefBytes))
	}
	if !strings.Contains(err.Error(), "no provider proof checked out") || strings.Contains(err.Error(), "unconfirmed") {
		t.Fatalf("error = %q, want it to say no provider proof checked out, and not unconfirmed", err)
	}

	// The consumers' verification, on its own, still rejects a BEEF built
	// from this proof.
	merkleHex, err := buildMerklePathHex(height, 0, subjectHex, []string{badNodeHex})
	if err != nil {
		t.Fatal(err)
	}
	bogus, err := buildBEEF(subject, merkleHex)
	if err != nil {
		t.Fatal(err)
	}
	res, err := NewValidator(beefnormtest.Tracker{}.Add(blk)).ValidateBEEF(context.Background(), bogus)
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
// WhatsOnChain, whatever WhatsOnChain answers: a 200 with a height, a 500
// (an upstream failure, surfaced as an error) or a 404 (not found). Every
// request to a configured provider is counted, and the count must stay 0.
func TestTxStatusNeverCallsConfiguredProviders(t *testing.T) {
	for _, tc := range []struct {
		name      string
		code      int
		body      string
		wantErr   bool
		wantFound bool
	}{
		{"whatsonchain 200", http.StatusOK, `{"blockheight":900900}`, false, true},
		{"whatsonchain 500", http.StatusInternalServerError, "", true, false},
		{"whatsonchain 404", http.StatusNotFound, "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wocSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(wocSrv.Close)

			var providerHits atomic.Int32
			providerSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				providerHits.Add(1)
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
			f.SetTxFolder(txsource.NewFolderSource(t.TempDir(), 1_000_000, nil))

			st, err := f.TxStatus(statusTestTxID)
			if tc.wantErr != (err != nil) {
				t.Fatalf("TxStatus error = %v, want error: %v", err, tc.wantErr)
			}
			if err == nil && st.Found != tc.wantFound {
				t.Fatalf("got %+v, want Found=%v from WhatsOnChain alone", st, tc.wantFound)
			}
			if tc.wantFound && (!st.Mined || st.BlockHeight != 900900) {
				t.Fatalf("got %+v, want Mined at 900900 from WhatsOnChain", st)
			}
			if n := providerHits.Load(); n != 0 {
				t.Fatalf("TxStatus made %d request(s) to the configured providers, want 0", n)
			}
		})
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

	got, err := f.fetchRawTx(context.Background(), txid)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got != correctHex {
		t.Fatalf("got %q, want %q", got, correctHex)
	}
}
