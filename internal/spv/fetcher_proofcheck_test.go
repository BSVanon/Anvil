package spv

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/beefnorm/beefnormtest"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
)

// TestFetchBEEF_DefaultOrderBananaBlocksRootThenBitails runs the default
// provider order on the saved live replies: ARC not knowing the tx (404),
// no local folder, WhatsOnChain down, BananaBlocks answering in its real
// shape (a merkle-root target, so no height of its own), and Bitails
// answering with a block hash this node's headers hold. FetchBEEF must pass
// BananaBlocks' proof over as height-unresolved, ask Bitails, and build a
// BEEF that SPV-verifies.
//
// "WhatsOnChain down" is modelled as a slow 500 in the first case: with an
// instant failure, BananaBlocks' proof request falls inside its own pacing
// gap after its raw-tx request, and a paced provider is skipped rather than
// waited for, so its real reply shape would never reach the check. The
// second case is WhatsOnChain unreachable outright, which must also end in
// Bitails' proof.
func TestFetchBEEF_DefaultOrderBananaBlocksRootThenBitails(t *testing.T) {
	txid := readTxsourceFixture(t, "txid.txt")
	rawHex := readTxsourceFixture(t, "bananablocks_hex.txt")
	bbProof := readTxsourceFixture(t, "bananablocks_proof.json")
	btProof := readTxsourceFixture(t, "bitails_proof.json")

	var bb struct{ Target string }
	if err := json.Unmarshal([]byte(bbProof), &bb); err != nil {
		t.Fatal(err)
	}
	root, err := chainhash.NewHashFromHex(bb.Target) // the real merkle root of block 977000
	if err != nil {
		t.Fatal(err)
	}
	const height = uint32(977000)
	headers := newTestHeaders().withHash(t, "00000000000000001f621166eaeb96a1cc808357233d7e887db6a478f993f369", height)
	headers.roots[height] = root

	for _, tc := range []struct {
		name      string
		woc       func(t *testing.T) string
		wantBBHit bool
	}{
		{"whatsonchain answers 500 slowly", func(t *testing.T) string {
			return statusServer(t, http.StatusInternalServerError, 400*time.Millisecond).URL
		}, true},
		{"whatsonchain unreachable", func(t *testing.T) string {
			srv := httptest.NewServer(http.NotFoundHandler())
			srv.Close()
			return srv.URL
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wocURL := tc.woc(t)
			bbSrv := newProviderStub(t, bbProof, rawHex, 0)
			btSrv := newProviderStub(t, btProof, rawHex, 0)
			arc := statusServer(t, http.StatusNotFound, 0)

			f := NewProofFetcher(txrelay.NewARCClient(arc.URL, ""), slog.Default())
			f.SetBaseURL(wocURL)
			f.SetProviders(mustProviders(t, txsource.DefaultOrder, txsource.URLOverrides{
				WhatsOnChain: wocURL, BananaBlocks: bbSrv.URL, Bitails: btSrv.URL,
			}))
			f.SetHeaderLookup(headers)

			beef, source, err := f.FetchBEEF(txid)
			if err != nil {
				t.Fatalf("FetchBEEF: %v", err)
			}
			if source != txsource.Bitails {
				t.Fatalf("source = %q, want %q", source, txsource.Bitails)
			}
			if got := btSrv.proofHits.Load(); got != 1 {
				t.Fatalf("Bitails proof requests = %d, want 1", got)
			}
			if tc.wantBBHit && bbSrv.proofHits.Load() != 1 {
				t.Fatalf("BananaBlocks proof requests = %d, want 1 (its real reply shape must reach the check)", bbSrv.proofHits.Load())
			}
			requireSPVVerified(t, beefnormtest.Tracker{height: root}, beef)
		})
	}
}

// TestFetchBEEF_RootMismatchTriesNextProvider: BananaBlocks' proof is
// well-formed and has a height (ARC's), but the root it computes is not
// this node's header root at that height. FetchBEEF must pass it over and
// use Bitails' proof, which checks out.
func TestFetchBEEF_RootMismatchTriesNextProvider(t *testing.T) {
	const height = uint32(900810)
	fx := newProofFixture(t, 9101, height, 2, 1)
	// Another block's proof for the same position: beefnormtest derives every
	// off-path node from the block number, so the decoy's block is numbered
	// differently, and its nodes put fx.txid under a root no header holds.
	decoy := newProofFixture(t, 9102, height+1, 2, 1)
	blockHash := fakeBlockHash(1)
	headers := newTestHeaders().withBlock(t, fx.blk, blockHash)

	bbSrv := newProviderStub(t, tscBody(fx.txid, fx.index, "merkleRoot", displayHex(fx.blk.Root()), jsonStrings(decoy.nodes)), "", 0)
	btSrv := newProviderStub(t, tscBody(fx.txid, fx.index, "", blockHash, jsonStrings(fx.nodes)), "", 0)

	f := NewProofFetcher(txrelay.NewARCClient(arcHeightServer(t, fx.txid, height).URL, ""), slog.Default())
	f.SetTxFolder(writeFolderTx(t, fx.tx))
	f.SetProviders(mustProviders(t, []string{txsource.BananaBlocks, txsource.Bitails},
		txsource.URLOverrides{BananaBlocks: bbSrv.URL, Bitails: btSrv.URL}))
	f.SetHeaderLookup(headers)

	beef, source, err := f.FetchBEEF(fx.txid)
	if err != nil {
		t.Fatalf("FetchBEEF: %v", err)
	}
	if source != txsource.Bitails {
		t.Fatalf("source = %q, want %q (BananaBlocks' root does not match)", source, txsource.Bitails)
	}
	if bbSrv.proofHits.Load() != 1 || btSrv.proofHits.Load() != 1 {
		t.Fatalf("proof requests: BananaBlocks %d, Bitails %d; want 1 each", bbSrv.proofHits.Load(), btSrv.proofHits.Load())
	}
	requireSPVVerified(t, headers.roots, beef)
}

// TestFetchBEEF_FirstCheckedProofEndsTheSearch: once a provider's proof
// checks out, no later provider is asked, so its budget is not spent.
func TestFetchBEEF_FirstCheckedProofEndsTheSearch(t *testing.T) {
	const height = uint32(900820)
	fx := newProofFixture(t, 9111, height, 2, 2)
	blockHash := fakeBlockHash(2)
	headers := newTestHeaders().withBlock(t, fx.blk, blockHash)
	body := tscBody(fx.txid, fx.index, "", blockHash, jsonStrings(fx.nodes))
	btSrv := newProviderStub(t, body, "", 0)
	bbSrv := newProviderStub(t, body, "", 0)

	f := NewProofFetcher(nil, slog.Default())
	f.SetBaseURL(statusServer(t, http.StatusInternalServerError, 0).URL)
	f.SetTxFolder(writeFolderTx(t, fx.tx))
	f.SetProviders(mustProviders(t, []string{txsource.Bitails, txsource.BananaBlocks},
		txsource.URLOverrides{Bitails: btSrv.URL, BananaBlocks: bbSrv.URL}))
	f.SetHeaderLookup(headers)

	if _, source, err := f.FetchBEEF(fx.txid); err != nil || source != txsource.Bitails {
		t.Fatalf("FetchBEEF = (%q, %v), want source %q", source, err, txsource.Bitails)
	}
	if bbSrv.proofHits.Load() != 0 {
		t.Fatalf("BananaBlocks proof requests = %d, want 0 after Bitails' proof checked out", bbSrv.proofHits.Load())
	}
}

// TestFetchBEEF_NoProofChecksOutNamesTheReason: with every provider's proof
// passed over, the error says "no provider proof checked out" and why
// (height unresolved, or a root mismatch), and never "unconfirmed".
func TestFetchBEEF_NoProofChecksOutNamesTheReason(t *testing.T) {
	const height = uint32(900830)
	fx := newProofFixture(t, 9121, height, 2, 3)
	decoy := newProofFixture(t, 9122, height+1, 2, 3) // see TestFetchBEEF_RootMismatchTriesNextProvider

	cases := []struct {
		name    string
		arc     bool // ARC gives the height
		headers *testHeaders
		bb, bt  string
		want    []string
	}{
		{
			name:    "merkle-root targets and no height anywhere",
			headers: newTestHeaders().withBlock(t, fx.blk, ""),
			bb:      tscBody(fx.txid, fx.index, "merkleRoot", displayHex(fx.blk.Root()), jsonStrings(fx.nodes)),
			bt:      tscBody(fx.txid, fx.index, "merkleRoot", displayHex(fx.blk.Root()), jsonStrings(fx.nodes)),
			want:    []string{"no provider proof checked out", "height unresolved: the proof's target is a merkle root"},
		},
		{
			name:    "block hash these headers do not hold",
			headers: newTestHeaders().withBlock(t, fx.blk, ""),
			bb:      tscBody(fx.txid, fx.index, "", fakeBlockHash(3), jsonStrings(fx.nodes)),
			bt:      tscBody(fx.txid, fx.index, "", fakeBlockHash(3), jsonStrings(fx.nodes)),
			want:    []string{"no provider proof checked out", "height unresolved: this node's headers do not hold the block"},
		},
		{
			name:    "every root mismatches",
			arc:     true,
			headers: newTestHeaders().withBlock(t, fx.blk, ""),
			bb:      tscBody(fx.txid, fx.index, "merkleRoot", "", jsonStrings(decoy.nodes)),
			bt:      tscBody(fx.txid, fx.index, "merkleRoot", "", jsonStrings(decoy.nodes)),
			want:    []string{"no provider proof checked out", fmt.Sprintf("merkle root does not match this node's headers at height %d", height)},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bbSrv := newProviderStub(t, tc.bb, "", 0)
			btSrv := newProviderStub(t, tc.bt, "", 0)
			var arc *txrelay.ARCClient
			if tc.arc {
				arc = txrelay.NewARCClient(arcHeightServer(t, fx.txid, height).URL, "")
			}
			f := NewProofFetcher(arc, slog.Default())
			f.SetBaseURL(statusServer(t, http.StatusInternalServerError, 0).URL)
			f.SetTxFolder(writeFolderTx(t, fx.tx))
			f.SetProviders(mustProviders(t, []string{txsource.BananaBlocks, txsource.Bitails},
				txsource.URLOverrides{BananaBlocks: bbSrv.URL, Bitails: btSrv.URL}))
			f.SetHeaderLookup(tc.headers)

			_, _, err := f.FetchBEEF(fx.txid)
			if err == nil {
				t.Fatal("FetchBEEF succeeded with no proof that checks out")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Fatalf("error %q does not say %q", err, w)
				}
			}
			if strings.Contains(err.Error(), "unconfirmed") {
				t.Fatalf("error %q calls a mined tx unconfirmed", err)
			}
			if bbSrv.proofHits.Load() != 1 || btSrv.proofHits.Load() != 1 {
				t.Fatalf("proof requests: BananaBlocks %d, Bitails %d; want 1 each", bbSrv.proofHits.Load(), btSrv.proofHits.Load())
			}
		})
	}
}

// TestFetchBEEF_NoHeaderLookupUsesNoProviderProof: with a provider list but
// no header chain wired, no provider proof can be checked, so none is used.
func TestFetchBEEF_NoHeaderLookupUsesNoProviderProof(t *testing.T) {
	const height = uint32(900840)
	fx := newProofFixture(t, 9131, height, 1, 0)
	btSrv := newProviderStub(t, tscBody(fx.txid, fx.index, "", fakeBlockHash(4), jsonStrings(fx.nodes)), "", 0)

	f := NewProofFetcher(txrelay.NewARCClient(arcHeightServer(t, fx.txid, height).URL, ""), slog.Default())
	f.SetTxFolder(writeFolderTx(t, fx.tx))
	f.SetProviders(mustProviders(t, []string{txsource.Bitails}, txsource.URLOverrides{Bitails: btSrv.URL}))

	if _, _, err := f.FetchBEEF(fx.txid); err == nil || !strings.Contains(err.Error(), "no provider proof checked out") {
		t.Fatalf("FetchBEEF error = %v, want no provider proof checked out", err)
	}
}

// TestFetchBEEF_ProofCheckedAtEachResolvedHeight: when the height the
// proof's block-hash target resolves to and ARC's height differ, the proof
// is checked at each, the target's first, and used at the one whose header
// root it matches; a wrong height from either side does not discard a
// proof that checks out at the other.
func TestFetchBEEF_ProofCheckedAtEachResolvedHeight(t *testing.T) {
	const height = uint32(900850)
	fx := newProofFixture(t, 9141, height, 2, 1)
	other := newProofFixture(t, 9142, height-7, 2, 1) // a block at another height, with another root
	for _, tc := range []struct {
		name      string
		target    string // the block hash the proof names
		arcHeight uint32
	}{
		{"the target names another block, ARC's height is right", fakeBlockHash(5), height},
		{"the target is right, ARC's height is another block's", fakeBlockHash(6), height - 7},
	} {
		t.Run(tc.name, func(t *testing.T) {
			headers := newTestHeaders().withBlock(t, fx.blk, fakeBlockHash(6)).withBlock(t, other.blk, fakeBlockHash(5))
			btSrv := newProviderStub(t, tscBody(fx.txid, fx.index, "", tc.target, jsonStrings(fx.nodes)), "", 0)

			f := NewProofFetcher(txrelay.NewARCClient(arcHeightServer(t, fx.txid, tc.arcHeight).URL, ""), slog.Default())
			f.SetTxFolder(writeFolderTx(t, fx.tx))
			f.SetProviders(mustProviders(t, []string{txsource.Bitails}, txsource.URLOverrides{Bitails: btSrv.URL}))
			f.SetHeaderLookup(headers)

			beef, source, err := f.FetchBEEF(fx.txid)
			if err != nil || source != txsource.Bitails {
				t.Fatalf("FetchBEEF = (%q, %v), want source %q", source, err, txsource.Bitails)
			}
			requireSPVVerified(t, headers.roots, beef)
		})
	}
}
