package v3engine

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
	"github.com/bsv-blockchain/go-sdk/transaction/chaintracker"
)

// ErrGASPAnchorAboveHeaderTip marks a graph whose anchor check failed while
// one of its nodes proves a block above this node's header tip. The failure
// is about this node's headers being behind, not about the graph, so a sync
// must not move its cursor past the item (the next run, with headers caught
// up, can admit it).
var ErrGASPAnchorAboveHeaderTip = errors.New("GASP graph proves a block above the local header tip")

// graphProofHeights remembers, per graph, the highest block height a node's
// merkle proof names.
type graphProofHeights struct {
	mu      sync.Mutex
	heights map[transaction.Outpoint]uint32
}

func newGraphProofHeights() *graphProofHeights {
	return &graphProofHeights{heights: make(map[transaction.Outpoint]uint32)}
}

// note records the node's proof height under its graph, and under its own
// outpoint only when it names no graph: a root's graph includes every node
// below it, and a dependency is no longer checked as a graph of its own, so a
// key for it would never be forgotten.
func (g *graphProofHeights) note(node *gasp.Node) {
	if g == nil || node == nil || node.Proof == nil || *node.Proof == "" {
		return
	}
	path, err := transaction.NewMerklePathFromHex(*node.Proof)
	if err != nil || path == nil {
		return
	}
	keys := make([]transaction.Outpoint, 0, 2)
	if node.GraphID != nil {
		keys = append(keys, *node.GraphID)
	}
	if node.GraphID == nil {
		if tx, err := transaction.NewTransactionFromHex(node.RawTx); err == nil {
			keys = append(keys, transaction.Outpoint{Txid: *tx.TxID(), Index: node.OutputIndex})
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, key := range keys {
		if path.BlockHeight > g.heights[key] {
			g.heights[key] = path.BlockHeight
		}
	}
}

func (g *graphProofHeights) forget(graphID *transaction.Outpoint) {
	if g == nil || graphID == nil {
		return
	}
	g.mu.Lock()
	delete(g.heights, *graphID)
	g.mu.Unlock()
}

// explainAnchorFailure returns err, joined with ErrGASPAnchorAboveHeaderTip
// when the graph proves a block above the tracker's tip.
func (g *graphProofHeights) explainAnchorFailure(ctx context.Context, tracker chaintracker.ChainTracker, graphID *transaction.Outpoint, err error) error {
	if g == nil || tracker == nil || graphID == nil {
		return err
	}
	g.mu.Lock()
	highest := g.heights[*graphID]
	g.mu.Unlock()
	if highest == 0 {
		return err
	}
	tip, tipErr := tracker.CurrentHeight(ctx)
	if tipErr != nil || highest <= tip {
		return err
	}
	return fmt.Errorf("%w (proof at %d, tip %d): %w", ErrGASPAnchorAboveHeaderTip, highest, tip, err)
}
