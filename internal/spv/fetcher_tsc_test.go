package spv

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/BSVanon/Anvil/internal/beefnorm/beefnormtest"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// malformedNodes are the TSC node shapes that once panicked the conversion
// (a nil hash reaching MerklePath.Bytes), plus their near misses. Each
// value is a JSON value, as a provider would send it.
var malformedNodes = []struct{ name, json string }{
	{"zz", `"zz"`},
	{"empty", `""`},
	{"null", `null`},
	{"abcd", `"abcd"`},
	{"63 hex characters", `"` + strings.Repeat("a", 63) + `"`},
	{"65 hex characters", `"` + strings.Repeat("a", 65) + `"`},
	{"64 characters, not hex", `"` + strings.Repeat("g", 64) + `"`},
}

// TestTSCMerklePath_RefusesMalformedNodes: the conversion returns an error,
// never a path element with a nil hash, for every malformed node shape, at
// level 0 or above, on both the provider-list path (tscMerklePath) and the
// WhatsOnChain-only path (buildMerklePathHex).
func TestTSCMerklePath_RefusesMalformedNodes(t *testing.T) {
	fx := newProofFixture(t, 9201, 900900, 2, 1)
	for _, shape := range malformedNodes {
		var node string // as encoding/json hands it over: null becomes ""
		if err := json.Unmarshal([]byte(shape.json), &node); err != nil {
			t.Fatal(err)
		}
		for level := range fx.nodes {
			nodes := append([]string(nil), fx.nodes...)
			nodes[level] = node
			if _, err := tscMerklePath(fx.index, fx.txid, nodes); err == nil || !strings.Contains(err.Error(), "proof node") {
				t.Fatalf("%s at level %d: tscMerklePath error = %v, want a proof node error", shape.name, level, err)
			}
			if _, err := buildMerklePathHex(fx.blk.Number, fx.index, fx.txid, nodes); err == nil {
				t.Fatalf("%s at level %d: buildMerklePathHex accepted a malformed node", shape.name, level)
			}
		}
	}
	if _, err := tscMerklePath(fx.index, fx.txid, nil); err == nil {
		t.Fatal("tscMerklePath accepted a proof with no nodes")
	}
}

// TestTSCMerklePath_UppercaseAndDuplicateRules: BRC-10 hex is
// case-insensitive (the canonical TypeScript converter accepts either), so
// an uppercase node converts exactly as its lowercase form does; "*" is
// accepted as a right-hand sibling, where TSC uses it, and refused as a
// left-hand one, where TSC never does.
func TestTSCMerklePath_UppercaseAndDuplicateRules(t *testing.T) {
	fx := newProofFixture(t, 9202, 900901, 2, 1)
	upper := make([]string, len(fx.nodes))
	for i, n := range fx.nodes {
		upper[i] = strings.ToUpper(n)
	}
	lowPath, err := tscMerklePath(fx.index, fx.txid, fx.nodes)
	if err != nil {
		t.Fatal(err)
	}
	upPath, err := tscMerklePath(fx.index, fx.txid, upper)
	if err != nil {
		t.Fatalf("uppercase nodes refused: %v", err)
	}
	if !bytes.Equal(transaction.NewMerklePath(1, lowPath).Bytes(), transaction.NewMerklePath(1, upPath).Bytes()) {
		t.Fatal("uppercase nodes converted differently from lowercase")
	}

	// fx.index is 1: level 0's sibling (offset 0) is on the left, level 1's
	// (offset 1) on the right.
	if _, err := tscMerklePath(fx.index, fx.txid, []string{"*", fx.nodes[1]}); err == nil {
		t.Fatal(`"*" accepted as a left-hand sibling`)
	}
	path, err := tscMerklePath(fx.index, fx.txid, []string{fx.nodes[0], "*"})
	if err != nil {
		t.Fatalf(`"*" refused as a right-hand sibling: %v`, err)
	}
	if el := path[1][0]; el.Duplicate == nil || !*el.Duplicate || el.Offset != 1 || el.Hash != nil {
		t.Fatalf(`"*" at level 1 converted to %+v, want a duplicate at offset 1`, el)
	}
}

// TestFetchBEEF_MalformedProofNodeTriesNextProvider, one malformed shape per
// case: BananaBlocks' proof carries the malformed node (it would have ARC's
// height, so only the conversion can refuse it), and Bitails' proof is
// good. FetchBEEF must not panic, must treat the malformed proof as
// BananaBlocks' failure, and must use Bitails'.
func TestFetchBEEF_MalformedProofNodeTriesNextProvider(t *testing.T) {
	const height = uint32(900910)
	fx := newProofFixture(t, 9203, height, 2, 1)
	blockHash := fakeBlockHash(10)
	headers := newTestHeaders().withBlock(t, fx.blk, blockHash)
	good := jsonStrings(fx.nodes)

	const leftStar = `"*" as a left-hand sibling`
	cases := append(append([]struct{ name, json string }(nil), malformedNodes...),
		struct{ name, json string }{leftStar, `"*"`})
	for _, tc := range cases {
		for _, level := range []int{0, 1} {
			if tc.name == leftStar && level != 0 {
				continue // fx.index is 1: only level 0's sibling is on the left
			}
			t.Run(fmt.Sprintf("%s at level %d", tc.name, level), func(t *testing.T) {
				nodes := append([]string(nil), good...)
				nodes[level] = tc.json
				bbSrv := newProviderStub(t, tscBody(fx.txid, fx.index, "merkleRoot", displayHex(fx.blk.Root()), nodes), "", 0)
				btSrv := newProviderStub(t, tscBody(fx.txid, fx.index, "", blockHash, good), "", 0)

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
					t.Fatalf("source = %q, want %q", source, txsource.Bitails)
				}
				if bbSrv.proofHits.Load() != 1 || btSrv.proofHits.Load() != 1 {
					t.Fatalf("proof requests: BananaBlocks %d, Bitails %d; want 1 each", bbSrv.proofHits.Load(), btSrv.proofHits.Load())
				}
				requireSPVVerified(t, headers.roots, beef)
			})
		}
	}
}

// TestFetchBEEF_AcceptsUppercaseAndDuplicateNodes: the two node shapes TSC
// allows besides lowercase hex still check out and SPV-verify: uppercase
// hex, and "*" for the last transaction of a level with an odd count.
func TestFetchBEEF_AcceptsUppercaseAndDuplicateNodes(t *testing.T) {
	t.Run("uppercase", func(t *testing.T) {
		const height = uint32(900920)
		fx := newProofFixture(t, 9204, height, 2, 2)
		upper := make([]string, len(fx.nodes))
		for i, n := range fx.nodes {
			upper[i] = strings.ToUpper(n)
		}
		headers := newTestHeaders().withBlock(t, fx.blk, "")
		requireBananaBlocksProofUsed(t, fx.tx, height, fx.index, upper, headers)
	})

	t.Run(`"*" duplicate`, func(t *testing.T) {
		// A three-transaction block [a, b, c]: c, at index 2, is the last of
		// an odd level, so Bitcoin's rule hashes it with itself and TSC sends
		// "*" for its sibling. Root = H(H(a,b), H(c,c)).
		const height = uint32(900921)
		c := beefnormtest.Parent(9205, 1, 1000)
		a, b := chainhash.DoubleHashH([]byte("a")), chainhash.DoubleHashH([]byte("b"))
		ab := transaction.MerkleTreeParent(&a, &b)
		root := transaction.MerkleTreeParent(ab, transaction.MerkleTreeParent(c.TxID(), c.TxID()))
		headers := newTestHeaders()
		headers.roots[height] = root
		requireBananaBlocksProofUsed(t, c, height, 2, []string{"*", displayHex(ab)}, headers)
	})
}

// requireBananaBlocksProofUsed serves nodes as BananaBlocks' proof for tx,
// with ARC giving height, and requires FetchBEEF to use it and the BEEF to
// SPV-verify against headers.
func requireBananaBlocksProofUsed(t *testing.T, tx *transaction.Transaction, height uint32, index uint64, nodes []string, headers *testHeaders) {
	t.Helper()
	txid := tx.TxID().String()
	bbSrv := newProviderStub(t, tscBody(txid, index, "merkleRoot", "", jsonStrings(nodes)), "", 0)

	f := NewProofFetcher(txrelay.NewARCClient(arcHeightServer(t, txid, height).URL, ""), slog.Default())
	f.SetTxFolder(writeFolderTx(t, tx))
	f.SetProviders(mustProviders(t, []string{txsource.BananaBlocks}, txsource.URLOverrides{BananaBlocks: bbSrv.URL}))
	f.SetHeaderLookup(headers)

	beef, source, err := f.FetchBEEF(txid)
	if err != nil {
		t.Fatalf("FetchBEEF: %v", err)
	}
	if source != txsource.BananaBlocks {
		t.Fatalf("source = %q, want %q", source, txsource.BananaBlocks)
	}
	requireSPVVerified(t, headers.roots, beef)
}
