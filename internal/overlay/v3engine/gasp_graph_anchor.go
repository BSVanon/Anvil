package v3engine

import (
	"context"
	"fmt"

	"github.com/BSVanon/Anvil/internal/overlay/provenance"
	"github.com/BSVanon/Anvil/internal/sidecar"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/spv"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

type dryRunKey struct{}

// withDryRun marks a context whose topic-manager calls only look: a graph's
// anchor check asks the manager what it would admit, and admits nothing, so it
// must not leave a transition intent or mark the declared index dirty
// (intent_coordinator.go).
func withDryRun(ctx context.Context) context.Context {
	return context.WithValue(provenance.WithAdmissionDryRun(ctx), dryRunKey{}, true)
}

func isDryRun(ctx context.Context) bool {
	dry, _ := ctx.Value(dryRunKey{}).(bool)
	return dry
}

// validateGraphAnchor is the pinned ValidateGraphAnchor (go-overlay-services
// v1.3.1, engine/gasp-storage.go:310-371) over a memoized, bounded rebuild
// (gasp_graph_plan.go), with the v1.3.10 rule added (gasp-storage.go:383-390):
// an input that no held output answers, but that an earlier transaction of the
// graph admitted, is a previous coin, and that transaction's BEEF is merged so
// the topic manager can read it. A graph is walked from its root only, so a
// topical ancestor is not yet held when the root is checked. It runs the
// topic manager as a dry run.
func (s submitFinallyGASPStorage) validateGraphAnchor(ctx context.Context, record *graphRecord, graphID *transaction.Outpoint) error {
	plan, err := newGraphPlan(ctx, record, *graphID, s.rebuildLimit())
	if err != nil {
		return err
	}
	rootBeef, err := plan.beef(ctx, *graphID)
	if err != nil {
		return err
	}
	rootTx, err := transaction.NewTransactionFromBEEF(rootBeef)
	if err != nil {
		return err
	}
	if valid, err := spv.Verify(ctx, rootTx, s.eng.ChainTracker, nil); err != nil {
		return err
	} else if !valid {
		return engine.ErrGraphAnchorInvalidTx
	}
	admitted, err := s.admitsRootWithGraphCoins(provenance.WithGASPSync(withDryRun(ctx)), plan, graphID)
	if err != nil {
		return err
	}
	if !admitted {
		return engine.ErrGraphNoTopicalAdmittance
	}
	return nil
}

// admitsRootWithGraphCoins is the admittance pass of validateGraphAnchor, in
// plan order, ancestors first. It reports whether the graph admits its own
// root.
func (s submitFinallyGASPStorage) admitsRootWithGraphCoins(ctx context.Context, plan *graphPlan, graphID *transaction.Outpoint) (bool, error) {
	manager, ok := s.eng.GetTopicManager(s.topic)
	if !ok {
		return false, fmt.Errorf("%w (identify admissible outputs): %s", engine.ErrNoManagerForTopic, s.topic)
	}
	coins := make(map[transaction.Outpoint]struct{})
	graphBeefs := make(map[chainhash.Hash][]byte)
	for _, at := range plan.order {
		beefBytes, err := plan.beef(ctx, at)
		if err != nil {
			return false, err
		}
		beef, tx, txid, err := transaction.ParseBeef(beefBytes)
		if err != nil {
			return false, err
		}
		inpoints := make([]*transaction.Outpoint, len(tx.Inputs))
		for vin, input := range tx.Inputs {
			inpoints[vin] = &transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
		}
		outputs, err := s.eng.Storage.FindOutputs(ctx, inpoints, s.topic, nil, true)
		if err != nil {
			return false, err
		}
		previousCoins := make([]uint32, 0, len(tx.Inputs))
		for vin, output := range outputs {
			if output != nil {
				if output.Beef != nil {
					if err := beef.MergeBeef(output.Beef); err != nil {
						return false, fmt.Errorf("failed to merge BEEF for input %d: %w", vin, err)
					}
				}
				previousCoins = append(previousCoins, uint32(vin))
			} else if _, inGraph := coins[*inpoints[vin]]; inGraph {
				if ancestor, ok := graphBeefs[inpoints[vin].Txid]; ok {
					if err := beef.MergeBeefBytes(ancestor); err != nil {
						return false, fmt.Errorf("failed to merge graph BEEF for input %d: %w", vin, err)
					}
				}
				previousCoins = append(previousCoins, uint32(vin))
			}
		}
		admitCtx := sidecar.WithAdmissionSubject(ctx, txid, beefBytes, nil)
		admit, err := manager.IdentifyAdmissibleOutputs(admitCtx, beef, txid, previousCoins)
		if err != nil {
			return false, err
		}
		for _, vout := range admit.OutputsToAdmit {
			coins[transaction.Outpoint{Txid: *txid, Index: vout}] = struct{}{}
		}
		if len(admit.OutputsToAdmit) > 0 {
			graphBeefs[*txid] = beefBytes
		}
	}
	_, admitted := coins[*graphID]
	return admitted, nil
}
