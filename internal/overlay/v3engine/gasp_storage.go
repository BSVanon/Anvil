package v3engine

import (
	"context"
	"errors"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type submitFinallyGASPStorage struct {
	inner gasp.Storage
	eng   *engine.Engine
	topic string
	// proofs is the highest block height any node of a graph proves, by
	// graph, so a failed anchor check can tell "this node's headers are
	// behind" from "the graph is invalid" (gasp_anchor_height.go).
	proofs *graphProofHeights
	// graphs is the nodes of each graph, for the anchor check's in-graph
	// previous coins (gasp_graph_anchor.go).
	graphs *graphRecords
	// rebuildBytes is the most bytes the anchor check and the finalizing step
	// may rebuild for one graph; 0 means the default (gasp_graph_plan.go).
	rebuildBytes int64
}

func (s submitFinallyGASPStorage) rebuildLimit() int64 {
	if s.rebuildBytes <= 0 {
		return defaultGraphRebuildBytes
	}
	return s.rebuildBytes
}

var _ gasp.Storage = submitFinallyGASPStorage{}

// NewGASPStorage constructs the canonical storage behind Anvil's submit-finally
// boundary. FinalizeGraph is the only method in the pinned storage that submits.
// FindNeededInputs is Anvil's port (gasp_needed_inputs.go), so an input held
// only by the remote is requested instead of failing the node.
func NewGASPStorage(topic string, eng *engine.Engine, maxNodesInGraph *int, options ...GASPStorageOption) gasp.Storage {
	storage := submitFinallyGASPStorage{inner: engine.NewOverlayGASPStorage(topic, eng, maxNodesInGraph), eng: eng, topic: topic, proofs: newGraphProofHeights(), graphs: newGraphRecords()}
	for _, option := range options {
		option(&storage)
	}
	return storage
}

func (s submitFinallyGASPStorage) FindKnownUTXOs(ctx context.Context, since float64, limit uint32) ([]*gasp.Output, error) {
	return s.inner.FindKnownUTXOs(ctx, since, limit)
}

func (s submitFinallyGASPStorage) HasOutputs(ctx context.Context, outpoints []*transaction.Outpoint) ([]bool, error) {
	return s.inner.HasOutputs(ctx, outpoints)
}

func (s submitFinallyGASPStorage) HydrateGASPNode(ctx context.Context, graphID, outpoint *transaction.Outpoint, metadata bool) (*gasp.Node, error) {
	return s.inner.HydrateGASPNode(ctx, graphID, outpoint, metadata)
}

func (s submitFinallyGASPStorage) AppendToGraph(ctx context.Context, tx *gasp.Node, spentBy *transaction.Outpoint) error {
	if err := s.inner.AppendToGraph(ctx, tx, spentBy); err != nil {
		return err
	}
	s.proofs.note(tx)
	s.graphs.add(tx)
	return nil
}

// ValidateGraphAnchor checks a graph this storage recorded with Anvil's bounded
// check (validateGraphAnchor). A graph it holds no record of goes to the
// pinned check, which refuses it as missing.
func (s submitFinallyGASPStorage) ValidateGraphAnchor(ctx context.Context, graphID *transaction.Outpoint) error {
	record := s.graphs.snapshot(graphID)
	if record == nil {
		err := s.inner.ValidateGraphAnchor(ctx, graphID)
		if err == nil {
			return nil
		}
		return s.proofs.explainAnchorFailure(ctx, s.eng.ChainTracker, graphID, err)
	}
	err := s.validateGraphAnchor(ctx, record, graphID)
	if err == nil || errors.Is(err, ErrGASPGraphTooCostly) {
		return err
	}
	return s.proofs.explainAnchorFailure(ctx, s.eng.ChainTracker, graphID, err)
}

func (s submitFinallyGASPStorage) DiscardGraph(ctx context.Context, graphID *transaction.Outpoint) error {
	s.proofs.forget(graphID)
	s.graphs.forget(graphID)
	return s.inner.DiscardGraph(ctx, graphID)
}

func (s submitFinallyGASPStorage) FinalizeGraph(ctx context.Context, graphID *transaction.Outpoint) (err error) {
	if record := s.graphs.snapshot(graphID); record != nil {
		return s.finalizeRecordedGraph(ctx, record, graphID)
	}
	attemptCtx, coord, err := beginSubmitAttempt(ctx, s.eng)
	if err != nil {
		return err
	}
	defer func() {
		if errors.Is(err, ErrDeclaredStorageFull) {
			coord.recordStoredBytesRefusal(err, []string{s.topic})
		}
		_, err = submitResult(nil, err, coord.finish(attemptCtx), []string{s.topic})
	}()
	return s.inner.FinalizeGraph(attemptCtx, graphID)
}
