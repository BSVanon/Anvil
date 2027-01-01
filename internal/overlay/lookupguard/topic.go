package lookupguard

import (
	"context"
	"errors"
	"github.com/BSVanon/Anvil/internal/beefnorm"

	"github.com/BSVanon/Anvil/internal/overlay/routeguard"
	"github.com/bsv-blockchain/go-sdk/chainhash"

	"github.com/bsv-blockchain/go-overlay-services/pkg/core/engine"
	"github.com/bsv-blockchain/go-sdk/overlay/lookup"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// HydrateTopic builds the BRC-24 output list for a lookup backend that selects
// outpoints. One topic-scoped read both checks membership and loads the output.
func HydrateTopic(ctx context.Context, store engine.Storage, topic string, spent *bool, formulas []lookup.LookupFormula) (*lookup.LookupAnswer, error) {
	return hydrateTopic(ctx, store, topic, spent, formulas, (*transaction.Beef).AtomicBytes)
}

var (
	errHydratedOutputTooLarge = errors.New("hydrated output is too large")
	errHydratedPageFull       = errors.New("hydrated page is full")
)

func hydrateTopic(ctx context.Context, store engine.Storage, topic string, spent *bool, formulas []lookup.LookupFormula, atomicBytes func(*transaction.Beef, *chainhash.Hash) ([]byte, error)) (*lookup.LookupAnswer, error) {
	state, _ := ctx.Value(stateKey{}).(*queryState)
	bounded := state != nil
	if !bounded {
		state = &queryState{limitJSON: true}
	}
	page := newOutputPage(state.limitJSON)
	var byTxid map[chainhash.Hash][]byte
	if !state.limitJSON {
		page.binaryBuffers = make(map[*byte]struct{})
		byTxid = make(map[chainhash.Hash][]byte)
	}
	result, err := hydrate(formulas, state, page, func(formula *lookup.LookupFormula) (*lookup.OutputListItem, error) {
		// Check membership and spent status for every selected outpoint,
		// even when its transaction's BEEF is already on this page.
		var cached []byte
		if byTxid != nil && formula.Outpoint != nil {
			cached = byTxid[formula.Outpoint.Txid]
		}
		var output *engine.Output
		var err error
		h := state.hydrator
		if h.topic != nil || h.spent != nil {
			// Both the caller's topic scope and the service's declaration apply.
			if h.topic != nil && *h.topic != topic || h.spent != nil && spent != nil && *h.spent != *spent {
				return nil, nil
			}
			h.topic = &topic
			if h.spent == nil {
				h.spent = spent
			}
			output, err = h.find(ctx, store, formula.Outpoint, true)
		} else {
			output, err = store.FindOutput(ctx, formula.Outpoint, &topic, spent, cached == nil)
			if errors.Is(err, engine.ErrNotFound) {
				return nil, nil
			}
		}
		if err != nil || output == nil {
			return nil, err
		}
		if cached != nil {
			return &lookup.OutputListItem{Beef: cached, OutputIndex: output.Outpoint.Index}, nil
		}
		if output.Beef == nil {
			return nil, nil
		}
		if err := store.LoadAncillaryBeef(ctx, output); err != nil {
			return nil, err
		}
		if byTxid != nil {
			size, err := beefnorm.AtomicBEEFSize(output.Beef, output.Outpoint.Txid)
			if err != nil {
				return nil, err
			}
			if size > routeguard.LookupAllowance {
				return nil, errHydratedOutputTooLarge
			}
			if size > routeguard.LookupAllowance-page.binaryBytes {
				return nil, errHydratedPageFull
			}
		}
		beef, err := atomicBytes(output.Beef, &output.Outpoint.Txid)
		if err != nil {
			return nil, err
		}
		if byTxid != nil {
			byTxid[output.Outpoint.Txid] = beef
		}
		return &lookup.OutputListItem{Beef: beef, OutputIndex: output.Outpoint.Index}, nil
	})
	if err == nil && bounded {
		state.topicResult = &result
	}
	return result.Answer, err
}
