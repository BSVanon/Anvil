package v3engine

import (
	"github.com/bsv-blockchain/go-sdk/overlay"

	"github.com/BSVanon/Anvil/internal/counters"
)

// CountAdmittedSubmit counts one submit on the traffic counters when its
// STEAK admits at least one output. A resubmit of a transaction the node
// already holds comes back from the engine with empty instructions for that
// topic (engine.go: the already-applied branch), so it counts nothing; so
// does a STEAK that only retains coins.
func CountAdmittedSubmit(steak overlay.Steak) {
	for _, instructions := range steak {
		if instructions != nil && len(instructions.OutputsToAdmit) > 0 {
			counters.Submits.Inc()
			return
		}
	}
}
