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
}

var _ gasp.Storage = submitFinallyGASPStorage{}

// NewGASPStorage constructs the canonical storage behind Anvil's submit-finally
// boundary. FinalizeGraph is the only method in the pinned storage that submits.
func NewGASPStorage(topic string, eng *engine.Engine, maxNodesInGraph *int) gasp.Storage {
	return submitFinallyGASPStorage{inner: engine.NewOverlayGASPStorage(topic, eng, maxNodesInGraph), eng: eng}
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

func (s submitFinallyGASPStorage) FindNeededInputs(ctx context.Context, tx *gasp.Node) (*gasp.NodeResponse, error) {
	return s.inner.FindNeededInputs(ctx, tx)
}

func (s submitFinallyGASPStorage) AppendToGraph(ctx context.Context, tx *gasp.Node, spentBy *transaction.Outpoint) error {
	return s.inner.AppendToGraph(ctx, tx, spentBy)
}

func (s submitFinallyGASPStorage) ValidateGraphAnchor(ctx context.Context, graphID *transaction.Outpoint) error {
	return s.inner.ValidateGraphAnchor(ctx, graphID)
}

func (s submitFinallyGASPStorage) DiscardGraph(ctx context.Context, graphID *transaction.Outpoint) error {
	return s.inner.DiscardGraph(ctx, graphID)
}

func (s submitFinallyGASPStorage) FinalizeGraph(ctx context.Context, graphID *transaction.Outpoint) (err error) {
	attemptCtx, coord, err := beginSubmitAttempt(ctx, s.eng)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, coord.finish(attemptCtx)) }()
	return s.inner.FinalizeGraph(attemptCtx, graphID)
}
