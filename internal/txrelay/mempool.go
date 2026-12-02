package txrelay

import (
	"fmt"
	"sync"

	"github.com/BSVanon/Anvil/internal/envelope"
)

type mempoolEntry struct {
	raw   []byte
	floor envelope.EgressFloor
}

// Mempool is a simple in-memory transaction pool keyed by txid.
type Mempool struct {
	mu  sync.RWMutex
	txs map[string]mempoolEntry // txid hex → raw transaction bytes and local provenance
}

// NewMempool creates a new empty mempool.
func NewMempool() *Mempool {
	return &Mempool{txs: make(map[string]mempoolEntry)}
}

// Add stores a transaction. Returns an error if already present.
func (m *Mempool) Add(txid string, raw []byte) error {
	return m.AddFrom(txid, raw, envelope.EgressPublicOK)
}

// AddFrom stores a transaction with the floor snapshotted at first ingress.
func (m *Mempool) AddFrom(txid string, raw []byte, floor envelope.EgressFloor) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.txs[txid]; exists {
		return fmt.Errorf("tx %s already in mempool", txid)
	}
	if floor != envelope.EgressPublicOK {
		floor = envelope.EgressMembersOnly
	}
	m.txs[txid] = mempoolEntry{raw: raw, floor: floor}
	return nil
}

// Get retrieves a transaction by txid.
func (m *Mempool) Get(txid string) ([]byte, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.txs[txid]
	return entry.raw, ok
}

// GetWithFloor retrieves a transaction and its snapshotted egress floor.
func (m *Mempool) GetWithFloor(txid string) ([]byte, envelope.EgressFloor, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	entry, ok := m.txs[txid]
	if !ok {
		return nil, envelope.EgressMembersOnly, false
	}
	return entry.raw, entry.floor, true
}

// Has returns whether a transaction is in the mempool.
func (m *Mempool) Has(txid string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.txs[txid]
	return ok
}

// Remove deletes a transaction (e.g. after it's mined).
func (m *Mempool) Remove(txid string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.txs, txid)
}

// Count returns the number of transactions in the mempool.
func (m *Mempool) Count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.txs)
}
