package v3engine

import (
	"context"
	"errors"
	"testing"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type tipTracker struct{ tip uint32 }

func (tipTracker) IsValidRootForHeight(context.Context, *chainhash.Hash, uint32) (bool, error) {
	return false, nil
}
func (t tipTracker) CurrentHeight(context.Context) (uint32, error) { return t.tip, nil }

type anchorStub struct {
	gasp.Storage
	err error
}

func (s anchorStub) AppendToGraph(context.Context, *gasp.Node, *transaction.Outpoint) error {
	return nil
}
func (s anchorStub) ValidateGraphAnchor(context.Context, *transaction.Outpoint) error { return s.err }
func (s anchorStub) DiscardGraph(context.Context, *transaction.Outpoint) error        { return nil }

func provenNode(t *testing.T, graph *transaction.Outpoint, height uint32) *gasp.Node {
	t.Helper()
	isTxid := true
	hash := chainhash.HashH([]byte("leaf"))
	path := transaction.NewMerklePath(height, [][]*transaction.PathElement{{{Offset: 0, Hash: &hash, Txid: &isTxid}}})
	proof := path.Hex()
	return &gasp.Node{GraphID: graph, Proof: &proof}
}

// A graph whose anchor check fails while a node proves a block above this
// node's header tip is reported as that, so the page holds its cursor.
func TestGASPStorageNamesAnAnchorAboveTheHeaderTip(t *testing.T) {
	graph := &transaction.Outpoint{Txid: chainhash.HashH([]byte("graph")), Index: 0}
	failure := errors.New("graph anchor is not a valid transaction")
	for _, tc := range []struct {
		name  string
		tip   uint32
		above bool
	}{{"proof above tip", 100, true}, {"proof at tip", 200, false}, {"proof below tip", 300, false}} {
		storage := submitFinallyGASPStorage{
			inner:  anchorStub{err: failure},
			eng:    &engine.Engine{ChainTracker: tipTracker{tip: tc.tip}},
			proofs: newGraphProofHeights(),
		}
		if err := storage.AppendToGraph(context.Background(), provenNode(t, graph, 200), nil); err != nil {
			t.Fatal(err)
		}
		err := storage.ValidateGraphAnchor(context.Background(), graph)
		if !errors.Is(err, failure) {
			t.Fatalf("%s: the original failure was lost: %v", tc.name, err)
		}
		if got := errors.Is(err, ErrGASPAnchorAboveHeaderTip); got != tc.above {
			t.Fatalf("%s: above-tip = %v, want %v (%v)", tc.name, got, tc.above, err)
		}
	}
}

// A node noted under a graph leaves nothing behind once that graph is
// forgotten: no key of its own for a dependency that is never a graph.
func TestProofHeightsLeaveNoKeyAfterTheGraphIsForgotten(t *testing.T) {
	root := &transaction.Outpoint{Txid: chainhash.HashH([]byte("root"))}
	heights := newGraphProofHeights()
	node := provenNode(t, root, 900)
	node.RawTx = "01000000010000000000"
	heights.note(node)
	if len(heights.heights) != 1 {
		t.Fatalf("heights = %v, want the graph's key only", heights.heights)
	}
	heights.forget(root)
	if len(heights.heights) != 0 {
		t.Fatalf("heights left after forget: %v", heights.heights)
	}
}
