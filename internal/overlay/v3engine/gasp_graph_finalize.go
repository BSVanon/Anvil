package v3engine

import (
	"context"
	"log/slog"

	"github.com/BSVanon/Anvil/internal/errclass"
	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// finalizeRecordedGraph submits a graph's transactions the way the pinned
// FinalizeGraph does (go-overlay-services v1.3.1, engine/gasp-storage.go:
// 403-446): one engine submit per node, SubmitModeHistorical, the node's
// atomic BEEF tagged with this topic, stopping at the first error. Two things
// differ. The order is the plan's, every node after the nodes it spends, so a
// transaction is never submitted before its parent (the pinned order follows a
// sync.Map and can submit a child first, which the engine then counts as
// applied, dropping the root's admission). And a transaction already submitted
// in this call is not submitted twice, by txid value (the pinned tracker keys
// on a pointer, so it never matches). Each submit is its own attempt through
// SubmitParsedBeef (submit_boundary.go), the sole boundary for an engine submit.
func (s submitFinallyGASPStorage) finalizeRecordedGraph(ctx context.Context, record *graphRecord, graphID *transaction.Outpoint) error {
	ctx = provenance.WithGASPSync(ctx)
	plan, err := newGraphPlan(ctx, record, *graphID, s.rebuildLimit())
	if err != nil {
		return err
	}
	submitted := make(map[chainhash.Hash]struct{}, len(plan.order))
	for i, at := range plan.order {
		beef, err := plan.beef(ctx, at)
		if err != nil {
			return err
		}
		parsed, tx, txid, err := transaction.ParseBeef(beef)
		if err != nil {
			return err
		}
		if tx == nil {
			return engine.ErrNoTransactionInBEEF
		}
		if _, done := submitted[*txid]; done {
			continue
		}
		submitted[*txid] = struct{}{}
		if _, err := SubmitParsedBeef(ctx, s.eng, parsed, txid, []string{s.topic}, beef, nil, engine.SubmitModeHistorical, nil); err != nil {
			// No txid at Error level: the error text may carry one, so it
			// goes to Debug.
			slog.Error("GASP graph finalize: a transaction was refused", "topic", s.topic, "step", i+1, "of", len(plan.order))
			slog.Debug("GASP graph finalize error", "topic", s.topic, "error_class", errclass.ErrorClass(err))
			return err
		}
	}
	return nil
}
