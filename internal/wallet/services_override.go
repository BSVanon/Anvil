package wallet

import "github.com/bsv-blockchain/go-wallet-toolbox/pkg/wdk"

// StatusOverride lets the wallet repair answer GetStatusForTxIDs from the
// verdict evidence it gathered this cycle, before any upstream probe.
type StatusOverride interface {
	// StatusFor is called with the lowercase display-order txid hex. It returns
	// the detail to answer and true when the repair holds a current verdict for
	// that txid; otherwise false, and the normal probe runs.
	StatusFor(txid string) (wdk.TxStatusDetail, bool)
}

type statusOverrideSlot struct{ override StatusOverride }

// SetStatusOverride sets the status override GetStatusForTxIDs consults
// first; nil removes it. It is atomic and safe to call while the wallet's
// background tasks run.
func (s *AnvilServices) SetStatusOverride(o StatusOverride) {
	if s == nil {
		return
	}
	if o == nil {
		s.statusOverride.Store(nil)
		return
	}
	s.statusOverride.Store(&statusOverrideSlot{override: o})
}

// SetStatusOverride sets the status override on the wallet's services.
func (nw *NodeWallet) SetStatusOverride(o StatusOverride) {
	if nw == nil || nw.services == nil {
		return
	}
	nw.services.SetStatusOverride(o)
}

// overrideStatus is the override's answer for a lowercase txid, returned as
// given except that TxID is set to the key.
func (s *AnvilServices) overrideStatus(key string) (wdk.TxStatusDetail, bool) {
	slot := s.statusOverride.Load()
	if slot == nil {
		return wdk.TxStatusDetail{}, false
	}
	detail, ok := slot.override.StatusFor(key)
	if !ok {
		return wdk.TxStatusDetail{}, false
	}
	detail.TxID = key
	return detail, true
}
