package api

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/BSVanon/Anvil/internal/envelope"
	"github.com/BSVanon/Anvil/internal/headers"
	"github.com/BSVanon/Anvil/internal/spv"
	"github.com/BSVanon/Anvil/internal/txrelay"
	"github.com/BSVanon/Anvil/internal/txsource"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	p2pchainhash "github.com/libsv/go-p2p/chaincfg/chainhash"
)

// End to end through the real GET /tx/{txid}/beef handler, with a real
// validator over this node's header roots: a provider-list proof whose
// root those headers confirm is served and cached, and a proof for the
// wrong block is neither, whether the fetcher's own check refuses it or,
// with that check made to accept any root, the handler's validation does.

// ppHeaders is the fetcher's HeaderLookup: the block hashes it knows, and
// the header roots by height. anyRoot accepts every root, standing in for
// a fetcher-side check that lets everything through.
type ppHeaders struct {
	heights map[p2pchainhash.Hash]uint32
	roots   beefnormtest.Tracker
	anyRoot bool
}

func (h *ppHeaders) HeightForHash(hash *p2pchainhash.Hash) (uint32, error) {
	if ht, ok := h.heights[*hash]; ok {
		return ht, nil
	}
	return 0, errors.New("leveldb: not found")
}

func (h *ppHeaders) IsValidRootForHeight(ctx context.Context, root *chainhash.Hash, height uint32) (bool, error) {
	if h.anyRoot {
		return true, nil
	}
	return h.roots.IsValidRootForHeight(ctx, root, height)
}

// ppBitails is a Bitails answering every proof request with body, counting
// them, and 404 otherwise.
type ppBitails struct {
	*httptest.Server
	proofHits atomic.Int32
}

func newPPBitails(t *testing.T, body string) *ppBitails {
	t.Helper()
	b := &ppBitails{}
	b.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/proof") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		b.proofHits.Add(1)
		fmt.Fprint(w, body)
	}))
	t.Cleanup(b.Close)
	return b
}

// ppProof is Bitails' TSC proof of blk's first transaction, at index, with
// target as its block hash.
func ppProof(t *testing.T, blk *beefnormtest.Block, txid string, index uint64, target string) string {
	t.Helper()
	var nodes []string
	for level, elems := range blk.Proof(0).Path {
		n := len(nodes)
		for _, el := range elems {
			if el.Txid == nil || !*el.Txid {
				nodes = append(nodes, el.Hash.String())
			}
		}
		if len(nodes) != n+1 {
			t.Fatalf("test setup: level %d has %d siblings", level, len(nodes)-n)
		}
	}
	body, err := json.Marshal(map[string]any{"index": index, "txOrId": txid, "target": target, "nodes": nodes})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// ppServer is a Server with a real validator over roots, fetching through
// a ProofFetcher with the folder holding the tx, WhatsOnChain answering
// 500, and Bitails alone on the provider list.
func ppServer(t *testing.T, folderDir string, bitailsURL string, lookup *ppHeaders, roots beefnormtest.Tracker) (*Server, *spv.ProofStore) {
	t.Helper()
	hs, err := headers.NewTestStore(filepath.Join(t.TempDir(), "headers"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = hs.Close() })
	ps, err := spv.NewProofStore(filepath.Join(t.TempDir(), "proofs"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ps.Close() })
	es, err := envelope.NewStore(filepath.Join(t.TempDir(), "envelopes"), 3600, 65536)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = es.Close() })

	woc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(woc.Close)
	providers, err := txsource.NewProviders([]string{txsource.Bitails}, txsource.URLOverrides{Bitails: bitailsURL}, nil)
	if err != nil {
		t.Fatal(err)
	}
	fetcher := spv.NewProofFetcher(nil, slog.Default())
	fetcher.SetBaseURL(woc.URL)
	fetcher.SetTxFolder(txsource.NewFolderSource(folderDir, 1_000_000, nil))
	fetcher.SetProviders(providers)
	fetcher.SetHeaderLookup(lookup)

	return NewServer(ServerConfig{
		HeaderStore: hs, ProofStore: ps, EnvelopeStore: es, Validator: spv.NewValidator(roots),
		Broadcaster: txrelay.NewBroadcaster(txrelay.NewMempool(), nil, slog.Default()),
		AuthToken:   "test-token", Logger: slog.Default(), ProofFetcher: fetcher,
	}), ps
}

func ppGetBEEF(s *Server, txid string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tx/"+txid+"/beef", nil))
	return rec
}

func TestGetBEEF_ProviderProofServedOnlyWhenHeadersConfirmIt(t *testing.T) {
	const height = uint32(900950)
	tx := beefnormtest.Parent(9501, 1, 1000)
	txid := tx.TxID().String()
	// The tx's real block, at height, and a decoy that places it under
	// other siblings. beefnormtest derives a block's off-path nodes from
	// its number, so the decoy is numbered height+1; its proof is then
	// claimed for the real block's hash.
	blk := beefnormtest.NewBlock(height, 3, []*chainhash.Hash{tx.TxID()}, []uint64{5})
	decoy := beefnormtest.NewBlock(height+1, 3, []*chainhash.Hash{tx.TxID()}, []uint64{5})
	if blk.Root().IsEqual(decoy.Root()) {
		t.Fatal("test setup: the decoy block has the real block's root")
	}
	roots := beefnormtest.Tracker{}.Add(blk)
	blockHash := fmt.Sprintf("%064x", 0xb10c9500)
	hash, err := p2pchainhash.NewHashFromStr(blockHash)
	if err != nil {
		t.Fatal(err)
	}
	folder := t.TempDir()
	if err := os.WriteFile(filepath.Join(folder, txid+".tx"), tx.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	t.Run("a proof the headers confirm is served and cached", func(t *testing.T) {
		bt := newPPBitails(t, ppProof(t, blk, txid, 5, blockHash))
		s, ps := ppServer(t, folder, bt.URL, &ppHeaders{heights: map[p2pchainhash.Hash]uint32{*hash: height}, roots: roots}, roots)
		rec := ppGetBEEF(s, txid)
		var body struct{ Source, Confidence string }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil ||
			body.Source != txsource.Bitails || body.Confidence != spv.ConfidenceSPVVerified {
			t.Fatalf("GET beef: %d %s, want 200 from bitails, spv_verified", rec.Code, rec.Body.String())
		}
		if _, err := ps.GetBEEF(txid); err != nil {
			t.Fatalf("a served proof was not cached: %v", err)
		}
		again := ppGetBEEF(s, txid)
		if again.Code != http.StatusOK || json.Unmarshal(again.Body.Bytes(), &body) != nil || body.Source != spv.BEEFSourceCached {
			t.Fatalf("second GET: %d %s, want 200 from the cache", again.Code, again.Body.String())
		}
		if n := bt.proofHits.Load(); n != 1 {
			t.Fatalf("Bitails asked %d times, want 1 (the second answer is the cached one)", n)
		}
	})

	for _, tc := range []struct {
		name     string
		anyRoot  bool
		wantBody string
	}{
		{"the fetcher's check refuses a wrong-block proof", false, "no provider proof checked out"},
		{"with that check accepting any root, the handler's validation refuses it", true, "fetched proof failed local header verification"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bt := newPPBitails(t, ppProof(t, decoy, txid, 5, blockHash))
			lookup := &ppHeaders{heights: map[p2pchainhash.Hash]uint32{*hash: height}, roots: roots, anyRoot: tc.anyRoot}
			s, ps := ppServer(t, folder, bt.URL, lookup, roots)
			for i := 0; i < 2; i++ {
				rec := ppGetBEEF(s, txid)
				if rec.Code != http.StatusNotFound {
					t.Fatalf("GET %d: %d %s, want 404", i+1, rec.Code, rec.Body.String())
				}
				if i == 0 && !strings.Contains(rec.Body.String(), tc.wantBody) {
					t.Fatalf("GET 1: %s, want it to say %q", rec.Body.String(), tc.wantBody)
				}
				if strings.Contains(rec.Body.String(), "unconfirmed") {
					t.Fatalf("GET %d calls a mined tx unconfirmed: %s", i+1, rec.Body.String())
				}
				if _, err := ps.GetBEEF(txid); err == nil {
					t.Fatalf("GET %d: a wrong-block proof was cached", i+1)
				}
			}
			if bt.proofHits.Load() == 0 {
				t.Fatal("Bitails was never asked, so its proof was never refused")
			}
		})
	}
}
