package v3engine

import (
	"context"

	"errors"
	"fmt"
	"github.com/BSVanon/Anvil/internal/overlay/declared/admission"
	"slices"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-overlay-services/pkg/core/gasp"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// FindNeededInputs ports the pinned engine's OverlayGASPStorage.FindNeededInputs
// (go-overlay-services v1.3.1, engine/gasp-storage.go:150-233). An unmined
// node asks for every input, and a mined node asks for the topic manager's
// needed inputs only when its own output is not admissible on what is held
// here.
//
// Anvil's stripHeldInputs treats engine.ErrNotFound as a missing input to
// request (see stripHeldInputs below). The mined admission probe uses a dry
// run to avoid preparing transitions and skips the network acceptance check.
// For a mined network_accepted match that the network check would refuse,
// the pinned probe returns an error and this probe returns an empty input
// request. Final admission still refuses the match and writes nothing.
func (s submitFinallyGASPStorage) FindNeededInputs(ctx context.Context, node *gasp.Node) (*gasp.NodeResponse, error) {
	response := &gasp.NodeResponse{RequestedInputs: make(map[transaction.Outpoint]*gasp.NodeResponseData)}
	tx, err := transaction.NewTransactionFromHex(node.RawTx)
	if err != nil {
		return nil, err
	}
	if node.Proof == nil || *node.Proof == "" {
		for _, input := range tx.Inputs {
			outpoint := transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
			response.RequestedInputs[outpoint] = &gasp.NodeResponseData{Metadata: false}
		}
		return s.stripHeldInputs(ctx, response)
	}
	if tx.MerklePath, err = transaction.NewMerklePathFromHex(*node.Proof); err != nil {
		return nil, err
	}
	beef, err := transaction.NewBeefFromTransaction(tx)
	if err != nil {
		return nil, err
	}
	inpoints := make([]*transaction.Outpoint, len(tx.Inputs))
	for vin, input := range tx.Inputs {
		inpoints[vin] = &transaction.Outpoint{Txid: *input.SourceTXID, Index: input.SourceTxOutIndex}
	}
	outputs, err := s.eng.Storage.FindOutputs(ctx, inpoints, s.topic, nil, true)
	if err != nil {
		return nil, err
	}
	previousCoins := make([]uint32, 0, len(tx.Inputs))
	for vin, output := range outputs {
		if output == nil {
			continue
		}
		if output.Beef != nil {
			if err := beef.MergeBeef(output.Beef); err != nil {
				return nil, fmt.Errorf("failed to merge BEEF for input %d: %w", vin, err)
			}
		}
		previousCoins = append(previousCoins, uint32(vin))
	}
	manager, ok := s.eng.GetTopicManager(s.topic)
	if !ok {
		return nil, fmt.Errorf("%w (identify admissible outputs): %s", engine.ErrNoManagerForTopic, s.topic)
	}
	txid := tx.TxID()
	admit, err := manager.IdentifyAdmissibleOutputs(admission.WithInputDiscovery(withDryRun(ctx)), beef, txid, previousCoins)
	if err != nil {
		return nil, fmt.Errorf("failed to identify admissible outputs: %w", err)
	}
	if slices.Contains(admit.OutputsToAdmit, node.OutputIndex) {
		return response, nil
	}
	needed, err := manager.IdentifyNeededInputs(ctx, beef, txid)
	if err != nil {
		return nil, err
	}
	for _, outpoint := range needed {
		response.RequestedInputs[*outpoint] = &gasp.NodeResponseData{Metadata: true}
	}
	return s.stripHeldInputs(ctx, response)
}

// stripHeldInputs drops the inputs this node already holds in the topic. The
// pinned engine's strip (gasp-storage.go:253-262) expects a miss to read as
// (nil, nil) and fails the node on any error. Anvil's storage answers a miss
// with engine.ErrNotFound, so every node with an input held only elsewhere
// failed and took its page down with it. The canonical TypeScript strip
// (overlay-services src/GASP/OverlayGASPStorage.ts:164-180, over a findOutput
// typed Promise<Output | null>, src/storage/Storage.ts:31) keeps an input it
// does not find, so the node asks the remote for it. This does the same for
// engine.ErrNotFound and nil; any other read error still fails the node.
// Storage.FindOutput itself is unchanged for every other caller.
func (s submitFinallyGASPStorage) stripHeldInputs(ctx context.Context, response *gasp.NodeResponse) (*gasp.NodeResponse, error) {
	for outpoint := range response.RequestedInputs {
		found, err := s.eng.Storage.FindOutput(ctx, &outpoint, &s.topic, nil, false)
		if errors.Is(err, engine.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if found != nil {
			delete(response.RequestedInputs, outpoint)
		}
	}
	return response, nil
}
