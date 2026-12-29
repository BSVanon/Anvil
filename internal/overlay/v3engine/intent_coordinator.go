package v3engine

import (
	"context"

	declaredlookup "github.com/BSVanon/Anvil/internal/overlay/declared/lookup"
	"github.com/BSVanon/Anvil/internal/overlay/health"
	"github.com/bsv-blockchain/go-sdk/chainhash"
	"github.com/bsv-blockchain/go-sdk/transaction"
)

func markDeclaredDirty(manager string, service *declaredlookup.LookupService) {
	health.Default.SuggestDeclaredReindex(manager)
	_ = service.MarkDirty()
}

func (c *intentCoordinator) prepare(service *declaredlookup.LookupService) func(context.Context, *chainhash.Hash, []uint32, []*transaction.Outpoint) error {
	return func(ctx context.Context, txid *chainhash.Hash, outputs []uint32, removals []*transaction.Outpoint) error {
		if isDryRun(ctx) {
			return nil
		}
		token, ok := declaredlookup.IntentTokenFromContext(ctx)
		if !ok || !c.owns(token) {
			health.Default.SuggestDeclaredReindex(service.DeclaredManager())
			return service.MarkDirty()
		}
		return service.PrepareTransitions(txid, token, outputs, removals)
	}
}
