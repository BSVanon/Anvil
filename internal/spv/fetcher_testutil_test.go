package spv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BSVanon/Anvil/internal/beefnorm/beefnormtest"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
)

// Test support shared by the provider-proof tests: a header chain over
// chosen blocks, synthetic proofs, and provider stubs that count requests.

// testHeaders is a HeaderLookup over chosen blocks: HeightForHash knows the
// block hashes in heights, and IsValidRootForHeight compares against roots,
// the same way *headers.Store answers from its own chain.
type testHeaders struct {
	heights map[p2pchainhash.Hash]uint32
	roots   beefnormtest.Tracker
}

func newTestHeaders() *testHeaders {
	return &testHeaders{heights: map[p2pchainhash.Hash]uint32{}, roots: beefnormtest.Tracker{}}
}

// withBlock records blk's root at its height and, when blockHash (display
// hex) is set, that hash as the block at that height.
func (h *testHeaders) withBlock(t *testing.T, blk *beefnormtest.Block, blockHash string) *testHeaders {
	t.Helper()
	h.roots.Add(blk)
	if blockHash != "" {
		h.withHash(t, blockHash, blk.Number)
	}
	return h
}

func (h *testHeaders) withHash(t *testing.T, blockHash string, height uint32) *testHeaders {
	t.Helper()
	hash, err := p2pchainhash.NewHashFromStr(blockHash)
	if err != nil {
		t.Fatal(err)
	}
	h.heights[*hash] = height
	return h
}

func (h *testHeaders) HeightForHash(hash *p2pchainhash.Hash) (uint32, error) {
	if ht, ok := h.heights[*hash]; ok {
		return ht, nil
	}
	return 0, errors.New("leveldb: not found")
}

func (h *testHeaders) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	return h.roots.IsValidRootForHeight(ctx, root, height)
}

// fakeBlockHash is a display-order block hash for test block n.
func fakeBlockHash(n int) string { return fmt.Sprintf("%064x", 0xb10c0000+n) }

// proofFixture is a synthetic tx placed in a beefnormtest block, with its
// TSC proof nodes (display hex, level 0 first).
type proofFixture struct {
	tx    *transaction.Transaction
	txid  string
	blk   *beefnormtest.Block
	index uint64
	nodes []string
}

func newProofFixture(t *testing.T, seed uint64, height uint32, levels int, offset uint64) proofFixture {
	t.Helper()
	tx := beefnormtest.Parent(seed, 1, 1000)
	blk := beefnormtest.NewBlock(height, levels, []*chainhash.Hash{tx.TxID()}, []uint64{offset})
	mp := blk.Proof(0)
	nodes := make([]string, len(mp.Path))
	for level, elems := range mp.Path {
		for _, el := range elems {
			if el.Txid == nil || !*el.Txid {
				nodes[level] = displayHex(el.Hash)
			}
		}
		if nodes[level] == "" {
			t.Fatalf("test setup: no sibling at level %d", level)
		}
	}
	return proofFixture{tx: tx, txid: tx.TxID().String(), blk: blk, index: offset, nodes: nodes}
}

// tscBody is a TSC proof reply. rawNodes are JSON values, so a test can
// send null or any malformed string; see jsonStrings for plain nodes.
func tscBody(txid string, index uint64, targetType, target string, rawNodes []string) string {
	tt := ""
	if targetType != "" {
		tt = fmt.Sprintf(`"targetType":%q,`, targetType)
	}
	return fmt.Sprintf(`{"index":%d,"txOrId":%q,%s"target":%q,"nodes":[%s]}`, index, txid, tt, target, strings.Join(rawNodes, ","))
}

func jsonStrings(nodes []string) []string {
	out := make([]string, len(nodes))
	for i, n := range nodes {
		b, _ := json.Marshal(n)
		out[i] = string(b)
	}
	return out
}

// providerStub is one provider's test server. It answers proof requests
// (any path containing "/proof") with proofBody and raw-tx requests (a path
// ending "/hex") with rawHex, 404 for either when empty, after delay, and
// counts both.
type providerStub struct {
	*httptest.Server
	proofHits atomic.Int32
	rawHits   atomic.Int32
}

func newProviderStub(t *testing.T, proofBody, rawHex string, delay time.Duration) *providerStub {
	t.Helper()
	s := &providerStub{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		body := ""
		switch {
		case strings.Contains(r.URL.Path, "/proof"):
			s.proofHits.Add(1)
			body = proofBody
		case strings.HasSuffix(r.URL.Path, "/hex"):
			s.rawHits.Add(1)
			body = rawHex
		}
		if body == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(s.Close)
	return s
}

// statusServer answers every request with code after delay.
func statusServer(t *testing.T, code int, delay time.Duration) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(delay)
		w.WriteHeader(code)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// arcHeightServer is an ARC that knows txid as mined at height, with no
// merkle path of its own.
func arcHeightServer(t *testing.T, txid string, height uint32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"txid":%q,"txStatus":"MINED","blockHeight":%d}`, txid, height)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeFolderTx(t *testing.T, tx *transaction.Transaction) *txsource.FolderSource {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, tx.TxID().String()+".tx"), tx.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return txsource.NewFolderSource(dir, 1_000_000, nil)
}

func mustProviders(t *testing.T, order []string, o txsource.URLOverrides) *txsource.Providers {
	t.Helper()
	p, err := txsource.NewProviders(order, o, nil)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// requireSPVVerified fails unless beef verifies against tracker.
func requireSPVVerified(t *testing.T, tracker beefnormtest.Tracker, beef []byte) {
	t.Helper()
	res, err := NewValidator(tracker).ValidateBEEF(context.Background(), beef)
	if err != nil {
		t.Fatalf("validator error: %v", err)
	}
	if !res.Valid || res.Confidence != ConfidenceSPVVerified {
		t.Fatalf("expected an SPV-verified BEEF, got %+v", res)
	}
}

func readTxsourceFixture(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "txsource", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}
