package mempool

import "github.com/BSVanon/Anvil/internal/addrcheck"

// Has reports whether the address is being watched. An address that does not
// parse is not watched.
func (w *Watcher) Has(address string) bool {
	addr, err := addrcheck.ParseP2PKHAddress(address)
	if err != nil || len(addr.PublicKeyHash) != 20 {
		return false
	}
	var key [20]byte
	copy(key[:], addr.PublicKeyHash)
	w.mu.RLock()
	defer w.mu.RUnlock()
	_, ok := w.watches[key]
	return ok
}
