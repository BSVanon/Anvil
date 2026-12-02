// Package withheld owns the process-lifetime aggregate counters for items
// refused by the privacy boundary. It deliberately has no label dimension.
package withheld

import "sync/atomic"

// Key is one of the fixed counter-vector positions.
type Key uint8

const (
	EnvelopePush Key = iota
	EnvelopePull
	SHIP
	Messagebox
	TxRelay
	PEX
	ACME
	GASPPublic
	keyCount
)

var (
	names = [...]string{
		"envelope_push",
		"envelope_pull",
		"ship",
		"messagebox",
		"tx_relay",
		"pex",
		"acme",
		"gasp_public",
	}
	counters [keyCount]atomic.Uint64
)

// Add records count withheld items for a family.
func Add(key Key, count uint64) {
	if key < keyCount && count > 0 {
		counters[key].Add(count)
	}
}

// Increment records one withheld item for a family.
func Increment(key Key) { Add(key, 1) }

// Snapshot returns all fixed keys, including zero-valued counters.
func Snapshot() map[string]uint64 {
	out := make(map[string]uint64, len(names))
	for key, name := range names {
		out[name] = counters[key].Load()
	}
	return out
}

// Names returns the fixed public spelling of the aggregate vector.
func Names() []string { return append([]string(nil), names[:]...) }
