package main

import (
	"context"

	"github.com/BSVanon/Anvil/internal/overlay/federation"
	"github.com/BSVanon/Anvil/internal/overlay/publication"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

// Judge a queued transaction by the adverts it spends. A newly built
// surplus withdrawal may spend a duplicate of a wanted advert this pass.
func (r *advertRetention) reviewPublication(freshID string) func(publication.Entry) publication.RetryDecision {
	return func(entry publication.Entry) publication.RetryDecision {
		if r == nil {
			return publication.RetryEntry
		}
		beef, tx, _, err := transaction.ParseBeef(entry.Beef)
		if err != nil || tx == nil {
			return publication.PauseEntry
		}
		s := r.snapshot()
		decision := publication.RetryEntry
		var identity string
		for _, input := range tx.Inputs {
			source := beef.FindTransactionByHash(input.SourceTXID)
			if source == nil || uint64(input.SourceTxOutIndex) >= uint64(len(source.Outputs)) {
				continue
			}
			ad, err := federation.ParseAdvertisement(source.Outputs[input.SourceTxOutIndex].LockingScript)
			if err != nil {
				continue
			}
			if identity == "" {
				identity, err = r.advertiser.IdentityKeyHex(context.Background())
				if err != nil {
					return publication.PauseEntry
				}
			}
			if ad.IdentityKey != identity {
				return publication.DropEntry
			}
			if s.removed(ad.Protocol, ad.TopicOrService) {
				continue
			}
			if r.pauses(ad.Protocol, ad.TopicOrService, s) {
				decision = publication.PauseEntry
				continue
			}
			if r.retained(ad.Protocol, ad.TopicOrService, s) || entry.TxID != freshID && r.wanted(ad.Protocol, ad.TopicOrService) {
				return publication.DropEntry
			}
		}
		return decision
	}
}
