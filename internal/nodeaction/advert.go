package nodeaction

import (
	"context"

	"github.com/bsv-blockchain/go-sdk/overlay"
	"github.com/bsv-blockchain/go-sdk/transaction/template/pushdrop"
	"github.com/bsv-blockchain/go-sdk/wallet"
)

// AdvertUnlocker uses the SHIP and SLAP token derivation from BRC-88.
func AdvertUnlocker(ctx context.Context, w wallet.Interface, protocol overlay.Protocol) *pushdrop.Unlocker {
	id := protocol.ID()
	if id == "" {
		return nil
	}
	pd := pushdrop.PushDrop{Wallet: w}
	return pd.Unlock(ctx, wallet.Protocol{SecurityLevel: wallet.SecurityLevelEveryAppAndCounterparty, Protocol: string(id)},
		"1", wallet.Counterparty{Type: wallet.CounterpartyTypeAnyone}, wallet.SignOutputsAll, false)
}
