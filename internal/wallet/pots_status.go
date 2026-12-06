package wallet

import "context"

// SetBondSats configures how many identity-address satoshis the scanner keeps
// visible and isolated as proof of funds.
func (nw *NodeWallet) SetBondSats(sats int) {
	if nw == nil || nw.scanner == nil {
		return
	}
	if sats < 0 {
		sats = 0
	}
	nw.scanner.bondSats = uint64(sats)
}

// BondHeld returns the satoshis currently tracked in the isolated bond pot.
func (nw *NodeWallet) BondHeld(ctx context.Context) (uint64, error) {
	if nw == nil || nw.scanner == nil {
		return 0, nil
	}
	return nw.scanner.basketSatoshis(ctx, BondBasket)
}
